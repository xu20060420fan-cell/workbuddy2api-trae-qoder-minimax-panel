package minimax

import (
	"encoding/json"
	"fmt"
	"strings"
)

// OpenAI /v1/chat/completions 请求 → Anthropic /messages 请求。
//
// 覆盖：system、user/assistant 文本、assistant 的 tool_calls、role=tool 的工具结果、
// tools 定义、tool_choice、max_tokens/temperature/top_p/stop、stream。
// 不支持的多模态（图片/视频）会被忽略并保留文本，避免整请求失败。
func BuildRequest(raw []byte, bareModel string) (body []byte, stream bool, err error) {
	var in struct {
		Model       string           `json:"model"`
		Messages    []map[string]any `json:"messages"`
		MaxTokens   int              `json:"max_tokens"`
		Temperature *float64         `json:"temperature"`
		TopP        *float64         `json:"top_p"`
		Stop        any              `json:"stop"`
		Stream      bool             `json:"stream"`
		Tools       []map[string]any `json:"tools"`
		ToolChoice  any              `json:"tool_choice"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, false, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	model := strings.TrimSpace(bareModel)
	if model == "" {
		model = in.Model
	}

	maxTokens := in.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096 // Anthropic 必填；OpenAI 客户端常省略
	}

	var systemParts []string
	out := make([]map[string]any, 0, len(in.Messages))
	appendMsg := func(role string, blocks []map[string]any) {
		if len(blocks) == 0 {
			return
		}
		// Anthropic 要求 user/assistant 交替：相邻同角色合并成一条，块按序拼接。
		if n := len(out); n > 0 && out[n-1]["role"] == role {
			prev := out[n-1]["content"].([]map[string]any)
			out[n-1]["content"] = append(prev, blocks...)
			return
		}
		out = append(out, map[string]any{"role": role, "content": blocks})
	}

	for _, m := range in.Messages {
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer":
			systemParts = append(systemParts, textOf(m["content"]))
		case "user":
			appendMsg("user", []map[string]any{{"type": "text", "text": textOf(m["content"])}})
		case "assistant":
			var blocks []map[string]any
			if txt := textOf(m["content"]); txt != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": txt})
			}
			if tcs, ok := m["tool_calls"].([]any); ok {
				for _, t := range tcs {
					tc, _ := t.(map[string]any)
					fn, _ := tc["function"].(map[string]any)
					id, _ := tc["id"].(string)
					name, _ := fn["name"].(string)
					args := parseArgs(fn["arguments"])
					blocks = append(blocks, map[string]any{
						"type": "tool_use", "id": id, "name": name, "input": args,
					})
				}
			}
			appendMsg("assistant", blocks)
		case "tool":
			id, _ := m["tool_call_id"].(string)
			appendMsg("user", []map[string]any{{
				"type": "tool_result", "tool_use_id": id, "content": textOf(m["content"]),
			}})
		}
	}

	req := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages":   out,
		"stream":     in.Stream,
	}
	if len(systemParts) > 0 {
		req["system"] = strings.Join(systemParts, "\n\n")
	}
	if in.Temperature != nil {
		req["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		req["top_p"] = *in.TopP
	}
	if stops := stopList(in.Stop); len(stops) > 0 {
		req["stop_sequences"] = stops
	}
	if tools := convertTools(in.Tools); len(tools) > 0 {
		req["tools"] = tools
		if tc := convertToolChoice(in.ToolChoice); tc != nil {
			req["tool_choice"] = tc
		}
	}
	buf, err := json.Marshal(req)
	if err != nil {
		return nil, false, err
	}
	return buf, in.Stream, nil
}

// textOf 把 OpenAI 的 content（字符串或分块数组）压成纯文本。
func textOf(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, part := range c {
			p, _ := part.(map[string]any)
			if p == nil {
				continue
			}
			if t, _ := p["text"].(string); t != "" {
				sb.WriteString(t)
			}
		}
		return sb.String()
	}
	return ""
}

// parseArgs 工具参数：OpenAI 是 JSON 字符串，Anthropic 要对象。
func parseArgs(v any) map[string]any {
	switch a := v.(type) {
	case string:
		var m map[string]any
		if json.Unmarshal([]byte(a), &m) == nil && m != nil {
			return m
		}
	case map[string]any:
		return a
	}
	return map[string]any{}
}

// convertTools OpenAI function tools → Anthropic tools。
func convertTools(tools []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		fn, _ := t["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		if name == "" {
			continue
		}
		schema := fn["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		item := map[string]any{"name": name, "input_schema": schema}
		if d, _ := fn["description"].(string); d != "" {
			item["description"] = d
		}
		out = append(out, item)
	}
	return out
}

// convertToolChoice OpenAI tool_choice → Anthropic tool_choice。
func convertToolChoice(v any) map[string]any {
	switch c := v.(type) {
	case string:
		switch c {
		case "auto":
			return map[string]any{"type": "auto"}
		case "required":
			return map[string]any{"type": "any"}
		case "none":
			return nil
		}
	case map[string]any:
		if fn, ok := c["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name != "" {
				return map[string]any{"type": "tool", "name": name}
			}
		}
	}
	return nil
}

func stopList(v any) []string {
	switch s := v.(type) {
	case string:
		if s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if str, ok := x.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

// ConvertResponse 非流式：Anthropic message → OpenAI chat.completion。
func ConvertResponse(raw []byte, model string, created int64) ([]byte, error) {
	var in struct {
		ID      string `json:"id"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens          int `json:"input_tokens"`
			OutputTokens         int `json:"output_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
			CacheCreationTokens  int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("上游响应解析失败: %w", err)
	}
	var text strings.Builder
	var toolCalls []map[string]any
	for _, c := range in.Content {
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "tool_use":
			args := "{}"
			if len(c.Input) > 0 {
				args = string(c.Input)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": args},
			})
		}
	}
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	out := map[string]any{
		"id":      "chatcmpl-" + firstNonEmpty(in.ID, "minimax"),
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []map[string]any{{
			"index": 0, "message": msg, "finish_reason": mapStopReason(in.StopReason, len(toolCalls) > 0),
		}},
		"usage": buildOpenAIUsage(in.Usage.InputTokens, in.Usage.OutputTokens,
			in.Usage.CacheReadInputTokens, in.Usage.CacheCreationTokens),
	}
	return json.Marshal(out)
}

// mapStopReason Anthropic stop_reason → OpenAI finish_reason。
func mapStopReason(r string, hasTools bool) string {
	switch r {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "end_turn", "stop_sequence", "":
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	default:
		return "stop"
	}
}

// ParseUsage 从 Anthropic 非流式响应体提取用量。
//
// 与流式的 StreamUsage 同一口径（input_tokens/output_tokens/cache_*），
// 供 server 层回填自身日志统计（wb2api 运行日志的 token 列）。
func ParseUsage(raw []byte) (StreamUsage, bool) {
	var in struct {
		Usage struct {
			InputTokens          int64 `json:"input_tokens"`
			OutputTokens         int64 `json:"output_tokens"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
			CacheCreationTokens  int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return StreamUsage{}, false
	}
	// 两者全 0 = 上游没给有效用量（不当作 0 token 记录，避免污染统计）。
	if in.Usage.InputTokens == 0 && in.Usage.OutputTokens == 0 {
		return StreamUsage{}, false
	}
	return StreamUsage{
		InputTokens:        in.Usage.InputTokens,
		OutputTokens:       in.Usage.OutputTokens,
		CacheReadTokens:    in.Usage.CacheReadInputTokens,
		CacheCreationToken: in.Usage.CacheCreationTokens,
		HasUsage:           true,
	}, true
}

// buildOpenAIUsage 构造 OpenAI 兼容的 usage 对象（含缓存命中所有别名）。
//
// 为什么要输出这么多别名：不同下游读的字段不一样。
//   - OpenAI 标准 / 多数客户端：prompt_tokens_details.cached_tokens
//   - 部分国内中转与统计器：prompt_cache_hit_tokens / prompt_cache_miss_tokens
//   - Anthropic 风格消费方：cache_read_input_tokens
//
// 只给基础三个字段时，sub2api 这类中转站的「缓存命中」列会一直是空。
//
// ── 语义关键点（必须遵守）─────────────────────────────────────────
// Anthropic 的 input_tokens **不含**缓存命中部分；OpenAI 的 prompt_tokens
// **包含**缓存命中部分。所以：
//
//	OpenAI prompt_tokens = anthropic input_tokens + cache_read_input_tokens
//	prompt_cache_miss_tokens = anthropic input_tokens（本身就是未命中量）
//
// 实测佐证：上游曾返回 input_tokens=75 / cache_read_input_tokens=128——
// 输入比缓存还小，只能是「不含缓存」的语义。
//
// 早期实现直接把 input_tokens 当作 prompt_tokens 输出（漏加 cache_read），
// 于是下游按 prompt_tokens - cached_tokens 算未命中量时会得到负数、
// 被截断为 0，表现为「输入全是 0，全部算成缓存读取」。
func buildOpenAIUsage(input, output, cacheRead, cacheCreation int) map[string]any {
	if input < 0 {
		input = 0
	}
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheCreation < 0 {
		cacheCreation = 0
	}
	if output < 0 {
		output = 0
	}

	// OpenAI 口径的输入总量：未命中(Anthropic input) + 命中(cache_read)。
	promptTotal := input + cacheRead
	total := promptTotal + output

	out := map[string]any{
		"prompt_tokens":     promptTotal,
		"completion_tokens": output,
		"total_tokens":      total,
	}

	// 缓存族：只有在确实观测到缓存用量时才输出，避免给下游编造 0 值
	// （未启用缓存的请求不该出现「命中率 0%」这类噪声）。
	if cacheRead > 0 || cacheCreation > 0 {
		out["cache_read_input_tokens"] = cacheRead
		out["cache_creation_input_tokens"] = cacheCreation
		out["cached_tokens"] = cacheRead
		out["prompt_cache_hit_tokens"] = cacheRead
		// 未命中量 = Anthropic 的 input_tokens（它本身就是未走缓存的部分）。
		out["prompt_cache_miss_tokens"] = input
		out["prompt_cache_write_tokens"] = cacheCreation
		out["prompt_tokens_details"] = map[string]any{
			"cached_tokens": cacheRead,
		}
	}
	return out
}
