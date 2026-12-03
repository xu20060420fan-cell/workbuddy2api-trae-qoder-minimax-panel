package server

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/minimax"
	"github.com/linguo2625469/workbuddy2api-panel/internal/session"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

// MiniMax 通道：模型名带 "minimax:" 前缀时整条链路走 Anthropic 协议，
// 与 cn/global 的 WorkBuddy 号池、trae 通道互不影响。
//
// 账号来源：data/minimax_accounts.json（与面板签到/续期共用同一份文件）。
// 多账号能力由 minimax.Pool 提供：轮询、并发上限、冷却、熔断、模型级冷却、
// 自动续期、失败转移，以及本文件接入的会话粘性。

// minimaxModels 返回 MiniMax 侧模型名单。
//
// 纯动态：从号池任选一个健康账号拉上游目录。号池为空或全部不可用 → 不列出
// （绝不编造兜底名，避免客户端拿到打不通的模型名）。
//
// 性能约束：/v1/models 是同步 handler 且没有外层超时保护，若这里直连上游
// 慢一次，整个模型列表就会挂住（实测会把客户端拖到 45s+ 超时）。所以：
//   - 查询带硬超时（8s），超时即返回上级缓存/空列表；
//   - 结果按 TTL 缓存（10m），避免每次列模型都真打上游。
func (h *Handler) minimaxModels() []map[string]any {
	if h.cfg.Minimax == nil || h.cfg.MinimaxPool == nil {
		return nil
	}

	h.mmModelsMu.Lock()
	if time.Since(h.mmModelsAt) < minimaxModelsTTL && h.mmModelsCache != nil {
		out := h.mmModelsCache
		h.mmModelsMu.Unlock()
		return out
	}
	h.mmModelsMu.Unlock()

	acc := h.cfg.MinimaxPool.Pick(minimax.PickOptions{})
	if acc == nil {
		return nil
	}

	// 硬超时：宁可这次不列出，也不让 /v1/models 卡死。
	ctx, cancel := context.WithTimeout(h.baseCtx(), minimaxModelsTimeout)
	defer cancel()

	client := h.cfg.Minimax.ForRegion(acc.Region)
	models, err := client.ModelsWithToken(ctx, acc.AccessToken)
	if err != nil || len(models) == 0 {
		// 失败时回退到上一次成功的缓存（若有），避免抖动导致模型列表忽有忽无。
		h.mmModelsMu.Lock()
		out := h.mmModelsCache
		h.mmModelsMu.Unlock()
		return out
	}

	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		entry := map[string]any{
			"id":       "minimax:" + m.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "minimax",
			"name":     firstNonEmptyStr(m.Name, m.ID),
		}
		if m.Context > 0 {
			entry["context_length"] = m.Context
		}
		if m.Output > 0 {
			entry["max_output_tokens"] = m.Output
		}
		if m.ToolCall {
			entry["supports_tools"] = true
		}
		out = append(out, entry)
	}

	h.mmModelsMu.Lock()
	h.mmModelsCache = out
	h.mmModelsAt = time.Now()
	h.mmModelsMu.Unlock()
	return out
}

// minimaxChat 处理 minimax: 前缀的对话请求（流式/非流式）。
//
// 流程：协议转换 → 解析粘性 → 号池选号/续期/失败转移 → 转发 → 回写粘性。
func (h *Handler) minimaxChat(w http.ResponseWriter, r *http.Request, body []byte, bareModel string, st *chatStat) {
	if h.cfg.Minimax == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "minimax_disabled",
			"MiniMax 通道未启用")
		return
	}
	if h.cfg.MinimaxPool == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "minimax_pool_disabled",
			"MiniMax 号池未初始化")
		return
	}

	conv, stream, err := minimax.BuildRequest(body, bareModel)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	// 会话粘性：从请求体解析会话键，若该会话已绑定 minimax 账号则优先复用，
	// 保证同一会话的多轮请求落在同一账号（上游有会话上下文与风控亲和性）。
	sessKey, stickyID := h.minimaxSticky(body, bareModel)

	t0 := time.Now()
	res, err := h.cfg.MinimaxPool.Chat(r.Context(), h.cfg.Minimax, minimax.ChatRequest{
		Body:      conv,
		BareModel: bareModel,
		StickyID:  stickyID,
	})
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "minimax_error", err.Error())
		return
	}
	resp := res.Resp
	defer resp.Body.Close()
	if st != nil {
		st.ttfb = time.Since(t0)
		// 账号标识回填：日志行要能看出「哪个号服务的这次请求」。
		// 号池多账号下这项对排障很关键（额度/风控问题要能定位到具体账号）。
		st.uid = res.AccountID
		st.nick = res.AccountLabel
		st.attempts = res.Attempts
	}

	// 绑定/刷新粘性：本次成功的账号回写到会话键（下一轮优先用它）。
	if sessKey != "" && h.cfg.Session != nil && res.AccountID != "" {
		h.cfg.Session.Bind(sessKey, res.AccountID)
	}

	created := time.Now().Unix()
	modelName := "minimax:" + bareModel
	if stream {
		usage, err := minimax.WriteOpenAIStream(w, resp.Body, modelName, created)
		if err != nil {
			log.Printf("[minimax] 流式转发中断: %v", err)
		}
		// 回填用量：wb2api 自身日志/用量桶靠这些字段统计。
		// 早期实现完全没填 → 运行日志里 token 恒为 "-"，与响应里缺 usage 是同一个根因。
		if st != nil && usage.HasUsage {
			// 口径：OpenAI prompt_tokens = Anthropic input_tokens + 缓存命中量。
			// Anthropic 的 input_tokens 不含缓存部分，漏加会让"输入"偏小；
			// 用量桶再按 prompt-hit 算未命中就会得到负数（被截成 0）。
			st.promptTokens = usage.InputTokens + usage.CacheReadTokens
			st.completionTokens = usage.OutputTokens
			st.totalTokens = st.promptTokens + st.completionTokens
			st.toks = int(st.totalTokens)
			// 缓存命中：上游 Anthropic 协议给的槽位是 cache_read_input_tokens
			// （命中）/ cache_creation_input_tokens（本次新建，非命中）。
			//
			// 必须同时置 hasCache=true，否则统计侧（logfmt/usage 桶/reqlog）
			// 会把这段数据整体忽略——只赋 cacheHit 而不置标记，缓存命中率永远不显示。
			if usage.CacheReadTokens > 0 || usage.CacheCreationToken > 0 {
				st.cacheHit = usage.CacheReadTokens
				// 未命中 = Anthropic 的 input_tokens（它本身就是未走缓存的部分）
				// + 本次新建的缓存（creation 也算"未命中命中"）。
				st.cacheMiss = usage.InputTokens + usage.CacheCreationToken
				st.hasCache = true
			}
			h.recordMinimaxUsage(st, res, bareModel, t0, time.Since(t0), st.ttfb)
		}
		return
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "minimax_read", "读取上游响应失败: "+err.Error())
		return
	}
	out, err := minimax.ConvertResponse(raw, modelName, created)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "minimax_convert", err.Error())
		return
	}
	// 回填用量（非流式）：与流式同一套字段，保证两条路径的日志/用量桶一致。
	if st != nil {
		if pu, ok := minimax.ParseUsage(raw); ok {
			// 同流式口径：input + 缓存命中 = OpenAI 的 prompt_tokens。
			st.promptTokens = pu.InputTokens + pu.CacheReadTokens
			st.completionTokens = pu.OutputTokens
			st.totalTokens = st.promptTokens + st.completionTokens
			st.toks = int(st.totalTokens)
			// 缓存命中口径与流式一致（见流式分支注释：必须同时置 hasCache）。
			if pu.CacheReadTokens > 0 || pu.CacheCreationToken > 0 {
				st.cacheHit = pu.CacheReadTokens
				st.cacheMiss = pu.InputTokens + pu.CacheCreationToken
				st.hasCache = true
			}
			h.recordMinimaxUsage(st, res, bareModel, t0, time.Since(t0), st.ttfb)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// minimaxSticky 解析会话粘性绑定。
//
// 返回 (会话键, 已绑定的账号 ID)。会话键为空或不支持粘性时返回空串，
// 此时走普通轮询（不失败，只是不钉号）。
func (h *Handler) minimaxSticky(body []byte, bareModel string) (string, string) {
	if h.cfg.Session == nil {
		return "", ""
	}
	key := session.ExtractKey(body)
	if key == "" {
		return "", ""
	}
	// 传完整的 "minimax:<裸模型名>"：ResolveForModel 内部会用 ResolveModel 剥前缀，
	// 得到 realm=minimax、bare=<模型名>，再据此向号池要"该模型上可用"的账号。
	// 只传 "minimax" 会让 bare 变成 "minimax"，模型级冷却判定失真。
	if uid, ok := h.cfg.Session.ResolveForModel(key, "minimax:"+bareModel); ok {
		return key, uid
	}
	return key, ""
}

// truncateForErr 截断错误信息，避免把整段 HTML 塞进响应。
func truncateForErr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// minimaxPoolStats 暴露号池运行态（面板/诊断用）。
func (h *Handler) minimaxPoolStats() map[string]any {
	if h.cfg.MinimaxPool == nil {
		return nil
	}
	st := h.cfg.MinimaxPool.Stats()
	return map[string]any{
		"total":           st.Total,
		"ready":           st.Ready,
		"cooling":         st.Cooling,
		"tripped":         st.Tripped,
		"in_flight":       st.InFlight,
		"max_per_account": st.MaxPer,
		"accounts":        h.cfg.MinimaxPool.Snapshots(),
	}
}

var _ = fmt.Sprintf // 保留 fmt 引用（后续诊断文案使用）

// minimax 模型目录查询参数。
const (
	// minimaxModelsTimeout 单次拉目录的硬超时。/v1/models 无外层超时保护，
	// 这里必须自己兜住，否则上游慢会把整个模型列表拖死。
	minimaxModelsTimeout = 8 * time.Second
	// minimaxModelsTTL 目录缓存有效期。模型目录变动很少，10 分钟足够，
	// 又能避免每次列模型都真打上游。
	minimaxModelsTTL = 10 * time.Minute
)

// recordMinimaxUsage 记录一次 minimax 请求的用量到时序账本。
//
// 为什么需要独立函数：chatCompletions 里的 recordAttempt 是局部闭包，绑定了
// WorkBuddy 号池（pool.RecordTokenUsage 按 uid 记账、realm 从 auth.Auth 取）。
// minimax 走独立号池，账号不是 auth.Auth，不能复用那条链路；但**用量口径必须
// 一致**——否则面板「用量」页的 minimax 维度会缺 token/缓存命中，
// 表现为「缓存命中不显示」。
//
// realm 固定 "minimax"：与 resolveModel 的前缀枚举一致，便于用量页按域聚合。
func (h *Handler) recordMinimaxUsage(st *chatStat, res *minimax.ChatResult, bareModel string, started time.Time, total, ttfb time.Duration) {
	if h.cfg.Usage == nil || st == nil {
		return
	}
	model := bareModel
	if model == "" {
		model = st.model
	}
	// 速率：扣掉首 token 等待（与 WorkBuddy 口径一致，保证两域数字可比）。
	var tps float64
	hasTPS := false
	if st.completionTokens > 0 {
		if v, ok := tokensPerSecond(st.completionTokens, total, ttfb); ok {
			tps, hasTPS = v, true
		}
	}
	uid := ""
	if res != nil {
		uid = res.AccountID
	}
	h.cfg.Usage.Add(time.Now(), "minimax", uid, model, usage.Delta{
		PromptTokens:     st.promptTokens,
		HasPromptTokens:  st.promptTokens > 0,
		CompletionTokens: st.completionTokens,
		HasCompletion:    st.completionTokens > 0,
		TotalTokens:      st.totalTokens,
		HasTotal:         st.totalTokens > 0,
		HasCacheTokens:   st.hasCache,
		CacheHitTokens:   st.cacheHit,
		CacheMissTokens:  st.cacheMiss,
		LatencyMs:        total.Milliseconds(),
		HasLatency:       true,
		TokensPerSecond:  tps,
		HasTPS:           hasTPS,
	}, st.totalTokens > 0)
}
