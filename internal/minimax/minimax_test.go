package minimax

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 协议转换是这条通道最容易出错的地方（OpenAI ⇄ Anthropic），
// 这里锁死：system 归并、tool_calls/tool_result 映射、默认 max_tokens、
// 非流式响应与流式 SSE 的字段形态。

func TestBuildRequest(t *testing.T) {
	openai := []byte(`{
	  "model":"minimax:MiniMax-M3",
	  "stream":true,
	  "messages":[
	    {"role":"system","content":"你是助手"},
	    {"role":"user","content":"北京天气"},
	    {"role":"assistant","content":"我查一下","tool_calls":[
	      {"id":"call_1","type":"function","function":{"name":"weather","arguments":"{\"city\":\"北京\"}"}}]},
	    {"role":"tool","tool_call_id":"call_1","content":"晴 25℃"}
	  ],
	  "tools":[{"type":"function","function":{"name":"weather","description":"查天气",
	    "parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}],
	  "tool_choice":"auto"
	}`)

	body, stream, err := BuildRequest(openai, "MiniMax-M3")
	if err != nil {
		t.Fatalf("BuildRequest: %v", err)
	}
	if !stream {
		t.Fatal("stream 标记丢失")
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "MiniMax-M3" {
		t.Errorf("model 应为裸名，得到 %v", got["model"])
	}
	if got["max_tokens"].(float64) != 4096 {
		t.Errorf("max_tokens 缺省应补 4096，得到 %v", got["max_tokens"])
	}
	if got["system"] != "你是助手" {
		t.Errorf("system 未归并: %v", got["system"])
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("应合并成 3 条消息（user/assistant/tool_result），得到 %d: %v", len(msgs), msgs)
	}
	// assistant 的 tool_use
	asst := msgs[1].(map[string]any)
	blocks := asst["content"].([]any)
	hasToolUse := false
	for _, b := range blocks {
		bm := b.(map[string]any)
		if bm["type"] == "tool_use" {
			hasToolUse = true
			if bm["id"] != "call_1" || bm["name"] != "weather" {
				t.Errorf("tool_use 映射错误: %v", bm)
			}
			if in, ok := bm["input"].(map[string]any); !ok || in["city"] != "北京" {
				t.Errorf("工具参数应解析成对象: %v", bm["input"])
			}
		}
	}
	if !hasToolUse {
		t.Error("assistant 的 tool_calls 未转成 tool_use")
	}
	// tool → user/tool_result
	third := msgs[2].(map[string]any)
	if third["role"] != "user" {
		t.Errorf("tool 消息应转成 user，得到 %v", third["role"])
	}
	tb := third["content"].([]any)[0].(map[string]any)
	if tb["type"] != "tool_result" || tb["tool_use_id"] != "call_1" || tb["content"] != "晴 25℃" {
		t.Errorf("tool_result 映射错误: %v", tb)
	}
	// tools 定义
	tools := got["tools"].([]any)
	tool := tools[0].(map[string]any)
	if tool["name"] != "weather" || tool["input_schema"] == nil {
		t.Errorf("tools 转换错误: %v", tool)
	}
}

func TestConvertResponse(t *testing.T) {
	raw := []byte(`{
	  "id":"msg_1","type":"message","role":"assistant",
	  "content":[{"type":"text","text":"好的"},{"type":"tool_use","id":"tu_1","name":"weather","input":{"city":"北京"}}],
	  "stop_reason":"tool_use",
	  "usage":{"input_tokens":11,"output_tokens":7}
	}`)
	out, err := ConvertResponse(raw, "minimax:MiniMax-M3", 100)
	if err != nil {
		t.Fatalf("ConvertResponse: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	choice := got["choices"].([]any)[0].(map[string]any)
	msg := choice["message"].(map[string]any)
	if msg["content"] != "好的" {
		t.Errorf("文本内容错误: %v", msg["content"])
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("tool_calls 数量错误: %v", tcs)
	}
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason 应为 tool_calls，得到 %v", choice["finish_reason"])
	}
	usage := got["usage"].(map[string]any)
	if usage["prompt_tokens"].(float64) != 11 || usage["total_tokens"].(float64) != 18 {
		t.Errorf("usage 映射错误: %v", usage)
	}
}

func TestWriteOpenAIStream(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","role":"assistant"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"你"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"好"}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"weather"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"北京\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	if _, err := WriteOpenAIStream(rec, strings.NewReader(sse), "minimax:MiniMax-M3", 100); err != nil {
		t.Fatalf("WriteOpenAIStream: %v", err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"role":"assistant"`,
		`"content":"你"`,
		`"content":"好"`,
		`"name":"weather"`,
		`{\"city\":\"北京\"}`,
		`"finish_reason":"tool_calls"`,
		`data: [DONE]`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("SSE 输出缺少 %q\n实际:\n%s", want, body)
		}
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type 错误: %q", ct)
	}
}

// TestLoadCredentials 只验证解析逻辑（用临时 auth.json），不碰真实登录态。
func TestLoadCredentials(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/auth.json"
	raw := `{"schemaVersion":1,"records":{"com.minimax.mcode.oauth.prod.cn abc":{"accessToken":"tok-123","refreshToken":"rt-123","expiresAtMs":1792561562136}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINIMAX_AUTH_FILE", path)
	c, err := LoadCredentials()
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if c.AccessToken != "tok-123" || c.RefreshToken != "rt-123" {
		t.Errorf("解析错误: %+v", c)
	}
	if c.ExpiresAt.IsZero() {
		t.Error("expiresAtMs 未解析")
	}
}

// TestWriteOpenAIStreamEmitsUsage 验证流式响应会输出 usage chunk。
//
// 回归背景：早期实现完全不解析 SSE 里的 usage，导致下游（sub2api 中转、
// 面板、账单）统计到的 token 恒为 0——调用能用但用量全空，属于「静默失败」。
// Anthropic 的 usage 在 message_start 是 (0,0) 占位，真实值在 message_delta。
func TestWriteOpenAIStreamEmitsUsage(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":0,"output_tokens":0}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"你好"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":7,"output_tokens":28,"cache_read_input_tokens":197}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	usage, err := WriteOpenAIStream(rec, strings.NewReader(sse), "minimax:MiniMax-M3.1-Flash", 100)
	if err != nil {
		t.Fatalf("WriteOpenAIStream: %v", err)
	}

	// 1) 返回的用量正确（供 wb2api 自身日志统计）。
	if !usage.HasUsage {
		t.Fatal("应识别到 usage")
	}
	if usage.InputTokens != 7 || usage.OutputTokens != 28 {
		t.Errorf("token 统计错误：input=%d output=%d，期望 7/28", usage.InputTokens, usage.OutputTokens)
	}
	if usage.Total() != 35 {
		t.Errorf("total 应为 35，实际 %d", usage.Total())
	}
	if usage.CacheReadTokens != 197 {
		t.Errorf("cache_read 应为 197，实际 %d", usage.CacheReadTokens)
	}

	// 2) SSE 输出里必须带 usage chunk（下游统计的依据）。
	body := rec.Body.String()
	if !strings.Contains(body, `"usage"`) {
		t.Fatal("流式输出缺少 usage 字段（下游会统计为 0 token）")
	}
	// OpenAI 口径：prompt_tokens = Anthropic input(7) + 缓存命中(197) = 204
	if !strings.Contains(body, `"prompt_tokens":204`) {
		t.Errorf("usage 里 prompt_tokens 应为 204（input 7 + cache 197），实际输出：%s", body)
	}
	if !strings.Contains(body, `"completion_tokens":28`) {
		t.Errorf("usage 里 completion_tokens 应为 28，实际输出：%s", body)
	}
	if !strings.Contains(body, `"total_tokens":232`) {
		t.Errorf("usage 里 total_tokens 应为 232（204+28），实际输出：%s", body)
	}
}

// TestParseUsage 验证非流式响应用量解析。
func TestParseUsage(t *testing.T) {
	raw := []byte(`{"content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":7,"output_tokens":27,"cache_read_input_tokens":100}}`)
	u, ok := ParseUsage(raw)
	if !ok {
		t.Fatal("应解析出 usage")
	}
	if u.InputTokens != 7 || u.OutputTokens != 27 || u.Total() != 34 {
		t.Errorf("解析错误：input=%d output=%d total=%d", u.InputTokens, u.OutputTokens, u.Total())
	}
	if u.CacheReadTokens != 100 {
		t.Errorf("cache_read 应为 100，实际 %d", u.CacheReadTokens)
	}

	// 全 0 视为无有效用量（不污染统计）。
	if _, ok := ParseUsage([]byte(`{"usage":{"input_tokens":0,"output_tokens":0}}`)); ok {
		t.Error("全 0 不应判为有 usage")
	}
	// 非法 JSON 不 panic。
	if _, ok := ParseUsage([]byte(`not json`)); ok {
		t.Error("非法 JSON 不应判为有 usage")
	}
}

// TestStreamUsageCarriesCache 验证流式 usage 会带回缓存命中字段。
//
// 回归背景：Anthropic 用 cache_read_input_tokens 表示「命中」、
// cache_creation_input_tokens 表示「本次新建（未命中）」。早期实现只赋了
// cacheHit 却没置 hasCache 标记，导致用量桶统计整体忽略缓存维度——
// 表现为面板用量页「不显示缓存命中」，即使上游明明给了数据。
func TestStreamUsageCarriesCache(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":0,"output_tokens":0}}}`,
		``,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":7,"output_tokens":28,"cache_read_input_tokens":197,"cache_creation_input_tokens":12}}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	u, err := WriteOpenAIStream(rec, strings.NewReader(sse), "minimax:MiniMax-M3", 1)
	if err != nil {
		t.Fatalf("WriteOpenAIStream: %v", err)
	}
	if u.CacheReadTokens != 197 {
		t.Errorf("cache_read 应为 197，实际 %d", u.CacheReadTokens)
	}
	if u.CacheCreationToken != 12 {
		t.Errorf("cache_creation 应为 12，实际 %d", u.CacheCreationToken)
	}
}

// TestParseUsageCarriesCache 验证非流式用量同样带回缓存字段。
func TestParseUsageCarriesCache(t *testing.T) {
	raw := []byte(`{"usage":{"input_tokens":7,"output_tokens":28,"cache_read_input_tokens":197,"cache_creation_input_tokens":12}}`)
	u, ok := ParseUsage(raw)
	if !ok {
		t.Fatal("应解析出 usage")
	}
	if u.CacheReadTokens != 197 || u.CacheCreationToken != 12 {
		t.Errorf("缓存字段错误：read=%d creation=%d", u.CacheReadTokens, u.CacheCreationToken)
	}
}

// TestBuildOpenAIUsageCacheAliases 验证 usage 输出包含下游需要的所有缓存别名。
//
// 回归背景：只输出 prompt/completion/total 三个基础字段时，sub2api 这类
// 中转站的「缓存命中」列一直是空——它读的是 cache_read_input_tokens /
// prompt_cache_hit_tokens 这一族。cn: 通道早已对齐，minimax 曾漏掉。
func TestBuildOpenAIUsageCacheAliases(t *testing.T) {
	// 参数语义：input=7(未命中) output=28 cacheRead=197 cacheCreation=12
	out := buildOpenAIUsage(7, 28, 197, 12)

	// 基础字段：prompt_tokens 必须含缓存命中（OpenAI 口径）
	if out["prompt_tokens"] != 204 || out["completion_tokens"] != 28 || out["total_tokens"] != 232 {
		t.Errorf("基础字段错误（prompt 应为 7+197=204，total=204+28=232）：%v", out)
	}
	// 缓存别名（三个都要有，不同下游读不同名）
	for _, k := range []string{
		"cache_read_input_tokens", "cached_tokens", "prompt_cache_hit_tokens",
	} {
		if out[k] != 197 {
			t.Errorf("%s 应为 197，实际 %v", k, out[k])
		}
	}
	// 未命中 = Anthropic input（本身就是未走缓存的部分）
	if out["prompt_cache_miss_tokens"] != 7 {
		t.Errorf("prompt_cache_miss_tokens 应为 7，实际 %v", out["prompt_cache_miss_tokens"])
	}
	// 一致性：命中 + 未命中 必须等于 prompt_tokens（下游会按此校验）
	hit := out["prompt_cache_hit_tokens"].(int)
	miss := out["prompt_cache_miss_tokens"].(int)
	if hit+miss != out["prompt_tokens"].(int) {
		t.Errorf("hit(%d)+miss(%d) 应等于 prompt_tokens(%v)", hit, miss, out["prompt_tokens"])
	}
	if out["cache_creation_input_tokens"] != 12 || out["prompt_cache_write_tokens"] != 12 {
		t.Errorf("创建量字段错误：%v", out)
	}
	// 嵌套形态
	if d, ok := out["prompt_tokens_details"].(map[string]any); !ok || d["cached_tokens"] != 197 {
		t.Errorf("prompt_tokens_details.cached_tokens 错误：%v", out["prompt_tokens_details"])
	}
}

// TestBuildOpenAIUsageNoCache 验证未观测到缓存时不编造 0 值字段。
func TestBuildOpenAIUsageNoCache(t *testing.T) {
	out := buildOpenAIUsage(10, 5, 0, 0)
	if _, ok := out["prompt_cache_hit_tokens"]; ok {
		t.Error("无缓存观测时不该输出缓存字段（避免下游显示 0% 噪声）")
	}
	if _, ok := out["prompt_tokens_details"]; ok {
		t.Error("无缓存观测时不该输出 prompt_tokens_details")
	}
	if out["total_tokens"] != 15 {
		t.Errorf("total 应为 15，实际 %v", out["total_tokens"])
	}
}
