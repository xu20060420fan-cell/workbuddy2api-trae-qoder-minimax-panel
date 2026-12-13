package minimax

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// StreamUsage 流式响应的用量统计（Anthropic SSE 的 usage 汇总）。
//
// 为什么需要：OpenAI 协议里 usage 是客户端/中转站统计用量的唯一依据。
// 早期实现完全没解析 usage → 下游（sub2api、面板、账单）拿到的 token 全是 0。
// 本结构同时供「写入 OpenAI chunk 的 usage 字段」与「wb2api 自身日志统计」使用。
type StreamUsage struct {
	InputTokens        int64
	OutputTokens       int64
	CacheReadTokens    int64
	CacheCreationToken int64
	HasUsage           bool
}

// Total 总 token 数（输入 + 输出）。
func (u StreamUsage) Total() int64 { return u.InputTokens + u.OutputTokens }

// WriteOpenAIStream 把 Anthropic 的 SSE 流实时转成 OpenAI 的 chunk 流。
//
// Anthropic 事件：message_start / content_block_start / content_block_delta /
// content_block_stop / message_delta / message_stop；
// OpenAI 侧：每行 `data: {"choices":[{"delta":…}]}`，最后 `data: [DONE]`。
//
// 用量处理（关键）：
//   - message_start 里的 usage 是占位（input/output 常为 0），不可当准；
//   - message_delta 里的 usage 才是真实值（input_tokens/output_tokens/
//     cache_read_input_tokens）。收到后就地累积。
//   - 流结束时按 OpenAI 规范补发一个只带 usage 的 chunk（choices 为空），
//     这是流式响应携带 usage 的标准做法。
//
// 返回最终 usage，供调用方写自身日志/用量桶（wb2api 的 token 统计靠它）。
func WriteOpenAIStream(w http.ResponseWriter, body io.Reader, model string, created int64) (StreamUsage, error) {
	var usage StreamUsage

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	chunkID := fmt.Sprintf("chatcmpl-minimax-%d", created)
	writeRaw := func(payload map[string]any) error {
		buf, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", buf); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	write := func(delta map[string]any, finish any) error {
		return writeRaw(map[string]any{
			"id": chunkID, "object": "chat.completion.chunk",
			"created": created, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		})
	}

	if err := write(map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
		return usage, err
	}

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)

	toolIdx := map[int]int{} // Anthropic content block index → OpenAI tool_calls index
	nextTool := 0
	stopReason := ""
	sawTool := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, ":") {
			continue
		}
		data := strings.TrimPrefix(line, "data:")
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			// usage 在 message_start（占位）与 message_delta（真实值）都可出现。
			Usage struct {
				InputTokens          int64 `json:"input_tokens"`
				OutputTokens         int64 `json:"output_tokens"`
				CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
				CacheCreationTokens  int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}

		// 累积 usage：只认非零值，避免 message_start 的 (0,0) 占位覆盖真实值
		// 之外还误判「有 usage」（见下方 HasUsage 判定）。
		if ev.Usage.InputTokens > 0 {
			usage.InputTokens = ev.Usage.InputTokens
			usage.HasUsage = true
		}
		if ev.Usage.OutputTokens > 0 {
			usage.OutputTokens = ev.Usage.OutputTokens
			usage.HasUsage = true
		}
		if ev.Usage.CacheReadInputTokens > 0 {
			usage.CacheReadTokens = ev.Usage.CacheReadInputTokens
		}
		if ev.Usage.CacheCreationTokens > 0 {
			usage.CacheCreationToken = ev.Usage.CacheCreationTokens
		}

		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				toolIdx[ev.Index] = nextTool
				sawTool = true
				delta := map[string]any{
					"tool_calls": []map[string]any{{
						"index": nextTool, "id": ev.ContentBlock.ID, "type": "function",
						"function": map[string]any{"name": ev.ContentBlock.Name, "arguments": ""},
					}},
				}
				nextTool++
				if err := write(delta, nil); err != nil {
					return usage, err
				}
			}
		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				if err := write(map[string]any{"content": ev.Delta.Text}, nil); err != nil {
					return usage, err
				}
			case "input_json_delta":
				idx := toolIdx[ev.Index]
				delta := map[string]any{
					"tool_calls": []map[string]any{{
						"index":    idx,
						"function": map[string]any{"arguments": ev.Delta.PartialJSON},
					}},
				}
				if err := write(delta, nil); err != nil {
					return usage, err
				}
			}
		case "message_delta":
			if ev.Delta.StopReason != "" {
				stopReason = ev.Delta.StopReason
			}
		case "error":
			if ev.Error.Message != "" {
				_ = write(map[string]any{"content": ""}, nil)
				return usage, fmt.Errorf("minimax 流式错误: %s", ev.Error.Message)
			}
		}
	}

	// 收尾 chunk：带 finish_reason。
	if err := write(map[string]any{}, mapStopReason(stopReason, sawTool)); err != nil {
		return usage, err
	}

	// usage chunk（OpenAI 流式规范：choices 为空数组、只带 usage）。
	// 下游（sub2api 等中转站）靠它统计用量；缺失会导致「调用成功但 0 token」。
	if usage.HasUsage {
		if err := writeRaw(map[string]any{
			"id": chunkID, "object": "chat.completion.chunk",
			"created": created, "model": model,
			"choices": []map[string]any{},
			// 与 cn: 通道保持同一字段集（含缓存别名）：sub2api 等中转站
			// 靠 cache_read_input_tokens / prompt_cache_hit_tokens 统计缓存命中，
			// 只给基础三个字段会让它那边的「缓存命中」永远为空。
			"usage": buildOpenAIUsage(
				int(usage.InputTokens), int(usage.OutputTokens),
				int(usage.CacheReadTokens), int(usage.CacheCreationToken),
			),
		}); err != nil {
			return usage, err
		}
	}

	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		return usage, err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return usage, sc.Err()
}
