// minimax 号池驱动层：把「选号 → 续期 → 发请求 → 失败转移」串成一条链路。
//
// 设计要点（与 WorkBuddy 号池能力严格对齐）：
//  1. 轮询 + 失败转移：一次请求内按号池策略换号直到成功或候选耗尽。
//  2. 单账号并发上限：Acquire 占用名额，Release 归还（defer 保证异常路径也归还）。
//  3. 冷却/熔断：按上游错误语义分类退避（凭证失效 vs 限流 vs 模型级）。
//  4. 模型级冷却：上游明确说「该模型不可用」时只封模型不封账号。
//  5. 自动续期：token 临期前自动 refresh 并写回号池文件（签到/反代共享 RT 链）。
//  6. 粘性：同一会话优先复用同一账号（由上层传入 StickyID，命中即用）。
package minimax

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// ChatRequest 一次对话请求（已完成 OpenAI→Anthropic 协议转换）。
type ChatRequest struct {
	Body      []byte
	BareModel string
	// StickyID 粘性账号 ID（空 = 不粘）。
	StickyID string
	// Region 期望区域（空 = 不限）。
	Region string
}

// ChatResult 一次对话成功结果。
type ChatResult struct {
	Resp *http.Response
	// AccountID 实际承载这次请求的账号 ID（供上层建立粘性绑定）。
	AccountID string
	// AccountLabel 账号显示名（日志/面板展示用）。
	AccountLabel string
	// Attempts 换号次数。
	Attempts int
}

// MaxAttempts 单次请求的基础换号次数上限。
//
// 实际上限会按号池规模放大（见 maxAttemptsFor）：号池越大越可能混着一批
// 余额耗尽/冷却的号，固定 4 次会出现「明明有可用号却没试到」的假失败。
const MaxAttempts = 4

// maxAttemptsFor 按号池规模算出本次允许的最大换号次数。
//
// 规则：至少 MaxAttempts 次；号池更大时按「候选数」放宽，但封顶 10 次，
// 避免病态情况下一个请求打穿整个池子造成长尾。
func (p *Pool) maxAttemptsFor(tried map[string]bool) int {
	n := 0
	if p != nil {
		n = p.Count()
	}
	limit := MaxAttempts
	// 候选越多，允许多试几个（每轮至少排除一个号，n 次内必定试遍全池）。
	if n > limit {
		limit = n
	}
	if limit > 10 {
		limit = 10
	}
	if limit < 1 {
		limit = 1
	}
	return limit
}

// Chat 执行一次对话请求，自动选号、续期、失败转移。
//
// 返回的 *http.Response 由调用方负责 Close（成功且流式时要在读完之后关）。
// 若全部账号失败，返回最后一个可诊断的错误。
func (p *Pool) Chat(ctx context.Context, c *Client, req ChatRequest) (*ChatResult, error) {
	if p == nil || c == nil {
		return nil, fmt.Errorf("minimax 号池未初始化")
	}
	tried := map[string]bool{}
	var lastErr error
	sticky := req.StickyID
	// 按号池规模放大换号次数：大池子里混着余额耗尽/冷却的号时，
	// 固定 4 次容易「没试到可用号就报失败」。
	maxAttempts := p.maxAttemptsFor(tried)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 选号与续期分两步做（而不是直接用 AcquireWithRefresh）：
		// 续期失败时要把**这个号**记进 tried，否则下一轮还会选到它，白白耗尽
		// 换号次数，最终把所有可用号都挡在门外。
		picked, err := p.Acquire(ctx, PickOptions{
			Model:    req.BareModel,
			Exclude:  tried,
			StickyID: sticky,
			Region:   req.Region,
		})
		if err != nil {
			// 选不到号：把最后一次的错误带出去（比笼统的「无账号」更有用）。
			if lastErr != nil {
				return nil, lastErr
			}
			// 整池无可用号 → 换号无意义，直接报错；
			// 单号故障 → 记下这个号接着试下一个（正常不会走到这里，兜底）。
			if isPoolExhausted(err) {
				return nil, err
			}
			continue
		}
		tried[picked.ID] = true

		acc, err := p.ensureRefresh(ctx, c, picked.ID)
		if err != nil {
			// 续期失败：该号凭证已废。ensureRefresh 内部已把它冷却，
			// 这里只要换下一个号重试即可——绝不能把单号故障升级成整请求失败。
			p.Release(picked.ID)
			lastErr = err
			sticky = "" // 粘性号续期失败：下一轮不要继续钉它
			log.Printf("[minimax] 账号=%s 续期失败（第 %d/%d 次尝试），换下一个号：%v",
				truncate(firstNonEmpty(firstNonEmpty(picked.Label, picked.UserName), picked.ID), 20),
				attempt, maxAttempts, err)
			continue
		}

		// 按账号区域选上游基址（global 号必须打 agent.minimax.io）。
		up := c.ForRegion(acc.Region)
		resp, err := up.DoWithToken(ctx, acc.AccessToken, req.Body)
		if err != nil {
			p.Release(acc.ID)
			// 网络层错误：软退避该账号后换下一个。
			p.MarkFailure(acc.ID, CoolSoft, req.BareModel, err.Error())
			lastErr = err
			sticky = "" // 粘性号失败：下一轮不要继续钉它
			continue
		}

		// 成功：清失败计数、归还名额（流式时调用方读完后才 Release 影响不大：
		// in-flight 只用于限流计数，这里在返回前归还，保持与 WorkBuddy 一致）。
		if resp.StatusCode == http.StatusOK {
			p.Release(acc.ID)
			p.MarkSuccess(acc.ID)
			return &ChatResult{
				Resp: resp, AccountID: acc.ID,
				AccountLabel: firstNonEmpty(acc.Label, acc.UserName),
				Attempts:     attempt,
			}, nil
		}

		// 失败：读一小段响应体用于归类，然后按类别退避。
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		p.Release(acc.ID)

		reason := strings.TrimSpace(string(snippet))
		kind := classifyUpstream(resp.StatusCode, reason)
		p.MarkFailure(acc.ID, kind, req.BareModel, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(reason, 300)))
		lastErr = fmt.Errorf("minimax 上游 HTTP %d: %s", resp.StatusCode, truncate(reason, 300))
		log.Printf("[minimax] 账号=%s 失败（第 %d/%d 次尝试）HTTP %d kind=%s：%s",
			truncate(acc.Label, 20), attempt, maxAttempts, resp.StatusCode, kind, truncate(reason, 160))

		// 无论哪类失败，都要换下一个号重试：
		//   - CoolHard（401/402 余额/403）：该号已不可用，换号；
		//   - CoolSoft（429/5xx）：瞬时问题，换号也一样能成功；
		//   - 模型级：换号确实可能成功（不同账号的模型可用性不同）。
		// 这里统一清空粘性，避免下一轮又钉回刚失败的号。
		sticky = ""
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("minimax 号池 %d 次尝试均失败", maxAttempts)
	}
	return nil, lastErr
}

// classifyUpstream 把上游 HTTP 状态码/错误体归类为冷却类型。
//
// 分类直接影响号池效率，必须按「失败是否可自愈」区分：
//   - CoolHard：凭证/余额类，重试无意义，需人工干预（重登/充值）→ 长退避。
//   - CoolSoft：瞬时限流/服务抖动，很快能恢复 → 短退避。
func classifyUpstream(status int, body string) CoolKind {
	b := strings.ToLower(body)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		// 401/403：token 失效或被风控 → 必须重新登录，长退避。
		return CoolHard
	case status == http.StatusPaymentRequired:
		// 402 insufficient_balance：账号余额耗尽。重试不会变好，且绝不该
		// 按短冷却反复打它（会持续浪费请求）→ 单独一类长退避（30m），
		// 等用户充值/签到回血后由 ensureRefresh/面板操作恢复。
		return CoolBalance
	case status == http.StatusTooManyRequests:
		return CoolSoft
	case status == http.StatusBadRequest:
		// 400 里区分「模型不可用」（模型级，MarkFailure 内部只封模型）
		// 与其它参数错误（软退避）。
		return CoolSoft
	case status >= 500:
		return CoolSoft
	}
	// 其它 4xx（如 404 模型不存在）：软退避。
	_ = b
	return CoolSoft
}

// HealthyAccounts 返回当前可用账号数（诊断/面板用）。
func (p *Pool) HealthyAccounts() int {
	return p.Stats().Ready
}

// DefaultTimeout 号池请求默认超时（与 Client 的 HTTP timeout 呼应）。
const DefaultTimeout = 120 * time.Second
