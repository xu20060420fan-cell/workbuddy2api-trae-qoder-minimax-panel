package server

import "testing"

// TestResponsesStreamUsageCarriesCache 验证流式 Responses 的 usage 会带缓存命中。
//
// 回归背景：usageObject 曾把 input_tokens_details.cached_tokens 硬编码为 0，
// 于是**流式** Responses 永远报告零缓存。而 sub2api 这类中转站正是走
// /v1/responses + stream:true 调用网关，导致它们记录的 cache_read_tokens 恒为 0
// ——只修非流式毫无作用，因为客户端根本不走那条路。
func TestResponsesStreamUsageCarriesCache(t *testing.T) {
	s := &responsesStream{
		usage: map[string]any{
			"prompt_tokens":     float64(905),
			"completion_tokens": float64(18),
			"total_tokens":      float64(1177),
			// minimax 通道补的缓存别名（与 cn: 通道一致）
			"cache_read_input_tokens": float64(197),
			"prompt_cache_hit_tokens": float64(197),
			"cached_tokens":           float64(197),
		},
	}
	u := s.usageObject()
	if u == nil {
		t.Fatal("usageObject 不应返回 nil")
	}
	details, ok := u["input_tokens_details"].(map[string]any)
	if !ok {
		t.Fatalf("缺少 input_tokens_details：%v", u)
	}
	if got := details["cached_tokens"]; got != float64(197) {
		t.Errorf("cached_tokens 应为 197，实际 %v（流式 Responses 丢失了缓存命中）", got)
	}
	// 语义校验：Responses 的 input_tokens 必须 >= cached_tokens。
	in := numberOf(u["input_tokens"])
	if in < 197 {
		t.Errorf("input_tokens(%d) 应不小于 cached_tokens(197)", in)
	}
}

// TestResponsesStreamUsageNoCache 无缓存观测时不编造命中值。
func TestResponsesStreamUsageNoCache(t *testing.T) {
	s := &responsesStream{
		usage: map[string]any{
			"prompt_tokens":     float64(10),
			"completion_tokens": float64(5),
			"total_tokens":      float64(15),
		},
	}
	u := s.usageObject()
	details, _ := u["input_tokens_details"].(map[string]any)
	// 用 numberOf 归一化：usageObject 兜底分支给的是 int 0，
	// 主分支给的是 float64，直接比较会因类型不同而误判。
	if got := numberOf(details["cached_tokens"]); got != 0 {
		t.Errorf("无缓存时应为 0，实际 %v", got)
	}
}
