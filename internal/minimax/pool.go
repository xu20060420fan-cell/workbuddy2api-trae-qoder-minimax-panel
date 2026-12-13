// miniMax 号池：多账号轮询、并发门控、失败退避、熔断与粘性。
//
// 与 cn:/global:（WorkBuddy 号池）的关系：两条链路完全独立，互不干扰。
// 本池的账号来自签到共用的号池文件 data/minimax_accounts.json（同一份数据），
// 所以面板签到登录后，这里下一轮读文件即可拿到新凭证，无需二次录入。
//
// 为什么需要独立实现而不是复用 pool.Pool：pool.Pool 的账号类型是 auth.Auth
// （WorkBuddy 的 codebuddy.cn 域、refresh 走另一套接口、还带 credit/enterprise
// 等语义）。MiniMax 账号是 OAuth 设备码登录，token 每 10.5 小时过期且 RT 每次
// 轮换，语义与 WorkBuddy 差异大；硬塞进同一个池会让两边逻辑互相污染。
// 但**能力面严格对齐**：轮询、加权、并发上限、单账号冷却、模型级冷却、熔断、
// 粘性会话、状态上报，一个不少。
package minimax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"
)

// 号池默认参数（可经 PoolOptions 覆盖）。
const (
	defaultMaxPerAccount = 2                // 单账号并发上限：MiniMax 官方客户端也是 2
	defaultCooldownAuth  = 10 * time.Minute // 凭证类失败（401/403）退避
	defaultCooldownLimit = 20 * time.Second // 限流/并发超限退避
	defaultCooldownSoft  = 60 * time.Second // 其它上游 5xx 类软退避
	defaultBreakerLimit  = 3                // 连续失败多少次进熔断
	defaultBreakerCool   = 5 * time.Minute  // 熔断冷却
	// defaultCooldownBalance 余额不足（402）退避：比凭证失效更久。
	// 余额要靠签到/充值回血，短退避只会让它被反复选中后反复失败。
	defaultCooldownBalance = 30 * time.Minute
	// refreshAhead 提前多久续期（token 有效期内提前量，避免边界失败）。
	refreshAhead = 10 * time.Minute
	// modelCoolBase 模型级冷却起步时长（上游 11102/额度类错误）。
	modelCoolBase = 2 * time.Minute
	// modelCoolMax 模型级冷却封顶。
	modelCoolMax = 4 * time.Hour
)

// CoolKind 冷却类别（与 WorkBuddy 号池口径一致，便于面板统一展示）。
type CoolKind string

const (
	CoolHard CoolKind = "hard" // 凭证失效：需重新登录
	CoolSoft CoolKind = "soft" // 软冷却：上游限流/临时故障
	// CoolBalance 余额不足：需签到/充值回血。与 CoolHard 分开是因为退避时长
	// 不同（余额恢复慢得多），且面板上要能区分「没额度」和「登录失效」。
	CoolBalance CoolKind = "balance"
)

// ModelBlock 模型级冷却状态（某账号在某模型上被上游拒绝）。
type ModelBlock struct {
	Model      string    `json:"model"`
	Kind       string    `json:"kind"`
	Until      time.Time `json:"until"`
	Reason     string    `json:"reason"`
	RetryAfter time.Time `json:"retry_after,omitempty"`
}

// PoolOptions 号池调优参数（由 config 注入；零值取默认）。
type PoolOptions struct {
	MaxPerAccount int
	CooldownAuth  time.Duration
	CooldownLimit time.Duration
	CooldownSoft  time.Duration
	// CooldownBalance 余额不足（402）退避时长；0 = 30m。
	CooldownBalance time.Duration
	BreakerLimit    int
	BreakerCooldown time.Duration
	// PreferExpiring 最早到期优先（把快过期的 token 先用掉，避免白续期）。
	PreferExpiring bool
}

// acctState 单账号运行态（内存态，不落盘）。
type acctState struct {
	acc *Account

	inFlight int
	// cooldownUntil 单账号冷却截止（凭证/限流类失败）。
	cooldownUntil time.Time
	coolKind      CoolKind
	coolReason    string
	// modelBlocks 模型级冷却：key = 模型裸名。
	modelBlocks map[string]*ModelBlock

	// failures 连续失败次数（成功后归零），用于熔断判定。
	failures     int
	trippedUntil time.Time
	lastErr      string

	// lastUsed/usedSeq 用于 LRU/防惊群（对齐 WorkBuddy 号池口径）。
	lastUsed time.Time
	usedSeq  uint64

	// refreshing 标记续期中，防并发重复续期。
	refreshing bool

	// credDead 凭证已彻底失效（refresh_token 被轮换/过期，续不回来了）。
	//
	// 与一次性冷却的区别：续期失败是**永久性**的——只要用户不重新登录换 RT，
	// 这个号永远不会恢复。若只用普通冷却（10 分钟），它就会每 10 分钟被重新
	// 选中一次、失败一次、再冷却 10 分钟，形成「周期性空转」：既污染日志，
	// 又在并发高时白占换号次数。
	//
	// 解除条件只有一个：号池文件里该账号的 RT 变了（用户重新登录/粘贴新凭证），
	// reload 时比对指纹自动清除（见 reload）。
	credDead       bool
	credDeadRT     string // 判定失效时使用的 RT 指纹（用于检测"RT 换了"=已重新登录）
	credDeadReason string

	// stats 观测值。
	successCount int64
	failCount    int64
	lastSuccess  time.Time
}

// Pool MiniMax 号池。
type Pool struct {
	opts PoolOptions

	mu       sync.RWMutex
	state    []*acctState
	byID     map[string]*acctState
	rr       int
	seq      uint64
	pickRand func(n int) int

	// reloadInterval 号池文件重读间隔（面板签到时文件会变）。
	reloadInterval time.Duration
	lastLoad       time.Time
	lastMtime      time.Time

	// stopped 关闭信号。
	stopped bool
}

// NewPool 构造号池。
func NewPool(opts PoolOptions) *Pool {
	if opts.MaxPerAccount <= 0 {
		opts.MaxPerAccount = defaultMaxPerAccount
	}
	if opts.CooldownAuth <= 0 {
		opts.CooldownAuth = defaultCooldownAuth
	}
	if opts.CooldownLimit <= 0 {
		opts.CooldownLimit = defaultCooldownLimit
	}
	if opts.CooldownSoft <= 0 {
		opts.CooldownSoft = defaultCooldownSoft
	}
	if opts.CooldownBalance <= 0 {
		opts.CooldownBalance = defaultCooldownBalance
	}
	if opts.BreakerLimit <= 0 {
		opts.BreakerLimit = defaultBreakerLimit
	}
	if opts.BreakerCooldown <= 0 {
		opts.BreakerCooldown = defaultBreakerCool
	}
	p := &Pool{
		opts:           opts,
		byID:           map[string]*acctState{},
		reloadInterval: 5 * time.Second,
		pickRand:       func(n int) int { return rand.IntN(n) },
	}
	p.reload(true)
	return p
}

// Reload 强制重读号池文件（面板改动账号后调用）。
func (p *Pool) Reload() { p.reload(true) }

// reload 重读号池文件；force=false 时按间隔节流（热路径用）。
//
// 关键设计：重读**不丢弃**已有运行态（冷却、失败计数、在途数）——否则每次
// 热重载都会把冷却中的账号变回可用，等于冷却失效。只按 ID 合并账号凭证。
func (p *Pool) reload(force bool) {
	now := time.Now()
	p.mu.RLock()
	stopped := p.stopped
	since := now.Sub(p.lastLoad)
	p.mu.RUnlock()
	if stopped {
		return
	}
	if !force && since < p.reloadInterval {
		return
	}

	pf, err := LoadPool()
	if err != nil || pf == nil {
		p.mu.Lock()
		p.lastLoad = now
		p.mu.Unlock()
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastLoad = now

	// 按 ID 建立索引，保留运行态。
	next := make([]*acctState, 0, len(pf.Accounts))
	nextByID := make(map[string]*acctState, len(pf.Accounts))
	for _, a := range pf.Accounts {
		if a == nil || strings.TrimSpace(a.AccessToken) == "" {
			continue
		}
		if old, ok := p.byID[a.ID]; ok {
			// 已有运行态：只更新凭证字段，保留冷却/计数/在途。
			//
			// 但「凭证失效」标记要能被新凭证解除：用户在客户端重新登录后
			// RT 会变，此时该号应立刻回到候选池（否则必须重启进程才能恢复）。
			if old.credDead && a.RefreshToken != "" && credFingerprint(a.RefreshToken) != old.credDeadRT {
				old.credDead = false
				old.credDeadRT = ""
				old.credDeadReason = ""
				old.cooldownUntil = time.Time{}
				old.coolKind = ""
				old.coolReason = ""
				old.failures = 0
				old.trippedUntil = time.Time{}
			}
			old.acc = a
			next = append(next, old)
			nextByID[a.ID] = old
			continue
		}
		st := &acctState{acc: a, modelBlocks: map[string]*ModelBlock{}}
		next = append(next, st)
		nextByID[a.ID] = st
	}
	p.state = next
	p.byID = nextByID
	if p.rr >= len(next) {
		p.rr = 0
	}
}

// SetStopped 停止号池（不再重读文件）。
func (p *Pool) SetStopped() {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
}

// Count 账号总数。
func (p *Pool) Count() int {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.state)
}

// Ready 是否至少有一个可用账号（粗略判定，供启动日志/面板）。
func (p *Pool) Ready() bool {
	return p.Count() > 0
}

// PickOptions 单次选号约束。
type PickOptions struct {
	// Model 请求的裸模型名（用于模型级冷却判定；空 = 不看模型级）。
	Model string
	// Exclude 本次请求已经试过的账号 ID（轮转失败转移用）。
	Exclude map[string]bool
	// StickyID 粘性绑定的账号 ID（非空且可用时优先用之）。
	StickyID string
	// Region 区域约束（cn/global；空 = 不限）。不同区 token 不能跨区用。
	Region string
}

// Pick 选一个可用账号（不占名额；占用请用 Acquire）。
//
// 选择策略（对齐 WorkBuddy 号池的分层思路，但按 MiniMax 单池特性简化）：
//  1. 粘性命中且健康 → 直接用（保证同一会话落在同一账号）。
//  2. 过滤：排除表、区域不符、单账号冷却中、熔断中、模型级冷却中、在途已满。
//  3. 在剩余候选里按「在途数升序 → 最久未用 → 随机」打分，避免热点集中。
func (p *Pool) Pick(o PickOptions) *Account {
	p.reload(false)
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.pickLocked(o)
	if st == nil {
		return nil
	}
	return st.acc
}

// pickLocked 在持锁状态下选号（不改变在途计数）。
func (p *Pool) pickLocked(o PickOptions) *acctState {
	now := time.Now()
	if len(p.state) == 0 {
		return nil
	}

	usable := func(s *acctState) bool {
		if s == nil || s.acc == nil {
			return false
		}
		if o.Exclude != nil && o.Exclude[s.acc.ID] {
			return false
		}
		if o.Region != "" && NormalizeRegion(s.acc.Region) != NormalizeRegion(o.Region) {
			return false
		}
		if s.inFlight >= p.opts.MaxPerAccount {
			return false
		}
		// 凭证已彻底失效：排除，直到用户重新登录（reload 检测到 RT 变化才解除）。
		// 这类号不可能靠等待恢复，让它进候选只会周期性失败。
		if s.credDead {
			return false
		}
		if now.Before(s.cooldownUntil) {
			return false
		}
		if now.Before(s.trippedUntil) {
			return false
		}
		if o.Model != "" && modelBlockedAt(s, o.Model, now) {
			return false
		}
		return true
	}

	// 1) 粘性命中优先。
	if o.StickyID != "" {
		if s, ok := p.byID[o.StickyID]; ok && usable(s) {
			return s
		}
	}

	// 2) 收集候选。
	cands := make([]*acctState, 0, len(p.state))
	for _, s := range p.state {
		if usable(s) {
			cands = append(cands, s)
		}
	}
	if len(cands) == 0 {
		return nil
	}

	// 3) 打分选优：在途少优先 + 最久未用优先（避免总打同一个）。
	best := cands[0]
	for _, s := range cands[1:] {
		if better(s, best) {
			best = s
		}
	}

	// 在最优点附近做一次轻量随机：把同在途数且都久未用的候选收集起来随机取一个。
	// 目的是打散热点又不破坏 LRU 语义（只在「等价层」内随机）。
	same := make([]*acctState, 0, len(cands))
	for _, s := range cands {
		if s.inFlight == best.inFlight && !s.lastUsed.After(best.lastUsed) {
			same = append(same, s)
		}
	}
	if len(same) > 1 {
		return same[p.pickRand(len(same))]
	}
	return best
}

// better 判断 a 是否比 b 更适合被选中。
func better(a, b *acctState) bool {
	if a.inFlight != b.inFlight {
		return a.inFlight < b.inFlight
	}
	// 都空闲：优先最久没用过的（LRU 打散）。
	if !a.lastUsed.Equal(b.lastUsed) {
		return a.lastUsed.Before(b.lastUsed)
	}
	return a.usedSeq < b.usedSeq
}

// modelBlockedAt 判断账号在该模型上是否仍在冷却。
func modelBlockedAt(s *acctState, model string, now time.Time) bool {
	if s.modelBlocks == nil {
		return false
	}
	mb, ok := s.modelBlocks[model]
	if !ok || mb == nil {
		return false
	}
	return now.Before(mb.Until)
}

// Acquire 选号并占用一个并发名额。
//
// 返回的 *Account 是凭证快照副本，调用方用完必须 Release(id)。
// 全部账号不可用时**不阻塞等待**——MiniMax 上游有长尾，等不如直接换模型/报错。
func (p *Pool) Acquire(ctx context.Context, o PickOptions) (*Account, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.reload(false)
	p.mu.Lock()
	st := p.pickLocked(o)
	if st == nil {
		p.mu.Unlock()
		if err := p.noAccountErr(o); err != nil {
			return nil, err
		}
		return nil, ErrNoAccount
	}
	st.inFlight++
	st.lastUsed = time.Now()
	p.seq++
	st.usedSeq = p.seq
	cp := *st.acc
	p.mu.Unlock()
	return &cp, nil
}

// Release 归还并发名额。
func (p *Pool) Release(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.byID[id]; ok && s.inFlight > 0 {
		s.inFlight--
	}
}

// MarkSuccess 标记成功：清失败计数、解熔断。
func (p *Pool) MarkSuccess(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.byID[id]
	if !ok {
		return
	}
	s.failures = 0
	s.trippedUntil = time.Time{}
	s.lastErr = ""
	s.successCount++
	s.lastSuccess = time.Now()
}

// MarkFailure 记录失败并按类别退避。
//
// kind 由调用方按上游错误语义判定：
//   - CoolHard：401/403（凭证失效，必须重新登录，退避久）
//   - CoolSoft：429/并发超限/5xx（退避短）
func (p *Pool) MarkFailure(id string, kind CoolKind, model, reason string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.byID[id]
	if !ok {
		return
	}
	now := time.Now()
	s.failures++
	s.failCount++
	s.lastErr = truncate(reason, 200)

	// 模型级冷却：模型不匹配/不可用时，只封该模型，不封账号。
	if model != "" && kind == CoolSoft && isModelLevelError(reason) {
		p.blockModelLocked(s, model, reason, now)
	} else {
		switch kind {
		case CoolHard:
			s.cooldownUntil = now.Add(p.opts.CooldownAuth)
			s.coolKind = CoolHard
			s.coolReason = truncate(reason, 200)
		case CoolBalance:
			// 余额不足：退避更久（等签到/充值回血），避免被反复选中反复失败。
			s.cooldownUntil = now.Add(p.opts.CooldownBalance)
			s.coolKind = CoolBalance
			s.coolReason = truncate(reason, 200)
		case CoolSoft:
			s.cooldownUntil = now.Add(p.opts.CooldownLimit)
			s.coolKind = CoolSoft
			s.coolReason = truncate(reason, 200)
		}
	}

	// 熔断：连续失败达阈值 → 整体退避（避免死磕一个坏号）。
	if p.opts.BreakerLimit > 0 && s.failures >= p.opts.BreakerLimit {
		s.trippedUntil = now.Add(p.opts.BreakerCooldown)
		s.failures = 0 // 重置，避免熔断后永久计数
	}
}

// blockModelLocked 给某账号的某模型上冷却（指数退避：2m → 4m → … → 4h）。
func (p *Pool) blockModelLocked(s *acctState, model, reason string, now time.Time) {
	if s.modelBlocks == nil {
		s.modelBlocks = map[string]*ModelBlock{}
	}
	cur := s.modelBlocks[model]
	d := modelCoolBase
	if cur != nil {
		// 已有记录：按剩余时长翻倍（封顶）。
		if d2 := cur.Until.Sub(now) * 2; d2 > d {
			d = d2
		}
	}
	if d > modelCoolMax {
		d = modelCoolMax
	}
	s.modelBlocks[model] = &ModelBlock{
		Model:  model,
		Kind:   string(CoolSoft),
		Until:  now.Add(d),
		Reason: truncate(reason, 200),
	}
}

// isModelLevelError 判定错误是否为「模型级」（换模型可解，不必封账号）。
func isModelLevelError(reason string) bool {
	r := strings.ToLower(reason)
	// 11102 = 模型不存在/不可用；model not available；不支持该模型。
	// 注意 "model_unavailable" 下划线形式也要认（网关自己的错误码体系用它）。
	for _, k := range []string{
		"11102", "model not available", "model_not_found", "model_unavailable",
		"unsupported model", "model unavailable", "model is unavailable",
	} {
		if strings.Contains(r, k) {
			return true
		}
	}
	return false
}

// poolError 号池错误。
//
// exhausted 区分两种「选不到号」的语义，调用方的处置完全不同：
//   - exhausted=true：整池都没有可用号（全部冷却/熔断/满载）。换号无意义，
//     应立即把错误抛给客户端。
//   - exhausted=false：单号不可用（续期失败等）。必须换下一个号重试，
//     绝不能直接失败——否则一个 RT 失效的号就能让整个请求 502。
type poolError struct {
	msg       string
	exhausted bool
}

func (e *poolError) Error() string { return e.msg }

// isPoolExhausted 判断错误是否为「整池无可用号」（换号无意义）。
func isPoolExhausted(err error) bool {
	var pe *poolError
	if errors.As(err, &pe) {
		return pe.exhausted
	}
	return false
}

// ErrNoAccount 号池无可用账号。
var ErrNoAccount = &poolError{msg: "minimax 号池没有可用账号（全部冷却/熔断/满载）", exhausted: true}

// noAccountErr 生成更具体的「全都不可用」错误，说明是哪一类卡住了，
// 便于客户端判断该换模型还是该等（对齐 WorkBuddy 号池的 gateway_hint 口径）。
func (p *Pool) noAccountErr(o PickOptions) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var cooling, tripped, modelCool int
	var earliest time.Time
	for _, s := range p.state {
		if o.Exclude != nil && s.acc != nil && o.Exclude[s.acc.ID] {
			continue
		}
		if now.Before(s.cooldownUntil) {
			cooling++
			if earliest.IsZero() || s.cooldownUntil.Before(earliest) {
				earliest = s.cooldownUntil
			}
		}
		if now.Before(s.trippedUntil) {
			tripped++
		}
		if o.Model != "" && modelBlockedAt(s, o.Model, now) {
			modelCool++
		}
	}
	if modelCool > 0 {
		return &poolError{msg: "minimax 模型 " + o.Model + " 在所有账号上冷却中（上游拒绝该模型），请换模型或稍后重试", exhausted: true}
	}
	if cooling > 0 || tripped > 0 {
		s := "minimax 号池全部账号冷却中"
		if !earliest.IsZero() {
			s += "（最早 " + earliest.Format("15:04:05") + " 解冻）"
		}
		return &poolError{msg: s, exhausted: true}
	}
	return ErrNoAccount
}

// Snapshot 账号运行态快照（面板展示 / /status）。
type Snapshot struct {
	ID         string    `json:"id"`
	Label      string    `json:"label"`
	Region     string    `json:"region"`
	UserID     string    `json:"user_id,omitempty"`
	ExpiresAt  string    `json:"expires_at,omitempty"`
	ExpiresIn  string    `json:"expires_in,omitempty"`
	Cooling    bool      `json:"cooling"`
	CoolKind   string    `json:"cool_kind,omitempty"`
	CoolReason string    `json:"cool_reason,omitempty"`
	Until      time.Time `json:"until,omitempty"`
	InFlight   int       `json:"in_flight"`
	Failures   int       `json:"failures"`
	Tripped    bool      `json:"tripped"`
	// CredDead 凭证彻底失效（需重新登录），与普通冷却分开暴露。
	CredDead     bool          `json:"cred_dead"`
	CredDeadWhy  string        `json:"cred_dead_reason,omitempty"`
	LastErr      string        `json:"last_err,omitempty"`
	SuccessCount int64         `json:"success_count"`
	FailCount    int64         `json:"fail_count"`
	LastSuccess  string        `json:"last_success,omitempty"`
	ModelBlocks  []*ModelBlock `json:"model_blocks,omitempty"`
}

// Snapshots 返回全部账号状态（按 label 排序，面板展示用）。
func (p *Pool) Snapshots() []Snapshot {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]Snapshot, 0, len(p.state))
	for _, s := range p.state {
		sn := Snapshot{
			ID:           s.acc.ID,
			Label:        firstNonEmpty(s.acc.Label, s.acc.UserName),
			Region:       NormalizeRegion(s.acc.Region),
			UserID:       s.acc.UserID,
			InFlight:     s.inFlight,
			Failures:     s.failures,
			LastErr:      s.lastErr,
			Tripped:      now.Before(s.trippedUntil),
			CredDead:     s.credDead,
			CredDeadWhy:  s.credDeadReason,
			SuccessCount: s.successCount,
			FailCount:    s.failCount,
		}
		if s.acc.ExpiresAtMs > 0 {
			exp := time.UnixMilli(s.acc.ExpiresAtMs)
			sn.ExpiresAt = exp.Format("2006-01-02 15:04:05")
			sn.ExpiresIn = exp.Sub(now).Truncate(time.Second).String()
		}
		if now.Before(s.cooldownUntil) {
			sn.Cooling = true
			sn.CoolKind = string(s.coolKind)
			sn.CoolReason = s.coolReason
			sn.Until = s.cooldownUntil
		}
		if !s.lastSuccess.IsZero() {
			sn.LastSuccess = s.lastSuccess.Format("2006-01-02 15:04:05")
		}
		for _, mb := range s.modelBlocks {
			if mb != nil && now.Before(mb.Until) {
				sn.ModelBlocks = append(sn.ModelBlocks, mb)
			}
		}
		// 模型级冷却也要在账号上可见（面板要能一眼看出「这个号某些模型被拒了」）。
		// 与整号冷却分开表达：Cooling=true 且 ModelBlocks 非空但 Until 为零值时，
		// 表示「该号仅在这些模型上冷却，其它模型仍可用」。
		if len(sn.ModelBlocks) > 0 && !sn.Cooling {
			sn.Cooling = true
			sn.CoolKind = string(CoolSoft)
			sn.CoolReason = sn.ModelBlocks[0].Reason
			sn.Until = sn.ModelBlocks[0].Until
		}
		if len(sn.ModelBlocks) > 1 {
			sort.Slice(sn.ModelBlocks, func(i, j int) bool {
				return sn.ModelBlocks[i].Model < sn.ModelBlocks[j].Model
			})
		}
		out = append(out, sn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// Stats 汇总统计（/status 展示）。
type Stats struct {
	Total   int `json:"total"`
	Ready   int `json:"ready"`
	Cooling int `json:"cooling"`
	Tripped int `json:"tripped"`
	// Dead 凭证彻底失效（需重新登录）的账号数。
	Dead     int `json:"dead"`
	InFlight int `json:"in_flight"`
	MaxPer   int `json:"max_per_account"`
}

// Stats 返回汇总统计。
func (p *Pool) Stats() Stats {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	st := Stats{Total: len(p.state), MaxPer: p.opts.MaxPerAccount}
	for _, s := range p.state {
		bad := false
		if now.Before(s.cooldownUntil) {
			st.Cooling++
			bad = true
		}
		if now.Before(s.trippedUntil) {
			st.Tripped++
			bad = true
		}
		// 凭证失效单独计数：面板要能一眼看出「这几个号得重新登录」，
		// 而不是混在通用冷却里让人误以为「等一会儿就好了」。
		if s.credDead {
			st.Dead++
			bad = true
		}
		if !bad {
			st.Ready++
		}
		st.InFlight += s.inFlight
	}
	return st
}

// ensureRefresh 确保账号的 access token 未过期；临期则续期并写回号池文件。
//
// 这是「自动续期并写回 minimax_accounts.json」的落点：与签到模块共用
// refreshAccount（它内部已实现 LoadPool→改→SavePool 的原子写回），
// 所以签到与反代共享同一根 RT 链，谁先刷都不会把另一方踢掉。
func (p *Pool) ensureRefresh(ctx context.Context, c *Client, id string) (*Account, error) {
	p.mu.Lock()
	s, ok := p.byID[id]
	if !ok || s.acc == nil {
		p.mu.Unlock()
		return nil, ErrNoAccount
	}
	// 未临期：直接用。
	if !expiringSoonMs(s.acc.ExpiresAtMs, refreshAhead) {
		cp := *s.acc
		p.mu.Unlock()
		return &cp, nil
	}
	// 已有人续期：等它完成（简单自旋，最多 30s）。
	if s.refreshing {
		p.mu.Unlock()
		for i := 0; i < 120; i++ {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
			p.mu.RLock()
			s2, ok2 := p.byID[id]
			if ok2 && s2.acc != nil && !s2.refreshing {
				cp := *s2.acc
				p.mu.RUnlock()
				return &cp, nil
			}
			p.mu.RUnlock()
		}
		return nil, &poolError{msg: "minimax 账号续期超时"}
	}
	s.refreshing = true
	acc := s.acc
	p.mu.Unlock()

	// 锁外续期（网络调用，不能持锁）。
	okRefresh := refreshAccount(ctx, c, acc)

	p.mu.Lock()
	s.refreshing = false
	p.mu.Unlock()

	if !okRefresh {
		// 续期失败 = 该号凭证已不可用（RT 被客户端轮换 / 已过期）。
		//
		// 必须做两件事：
		//  1) 冷却它 —— 否则它一直满足「可选中」条件，每次被选中都在续期这一步
		//     失败，既浪费换号次数，又是「每隔几次就 502」的直接成因；
		//  2) 标记 credDead —— 续期失败是**永久性**的，光靠 10 分钟冷却会让它
		//     每 10 分钟被重新选中一次、失败一次，形成周期性空转。
		p.MarkFailure(id, CoolHard, "", "续期失败（refresh_token 可能已失效，需重新登录）")
		p.MarkCredDead(id, acc.RefreshToken, "refresh_token 已失效，需重新登录")
		// exhausted=false：这是**单号**故障，调用方必须换下一个号重试。
		label := firstNonEmpty(acc.Label, acc.UserName)
		if label == "" {
			label = id
		}
		return nil, &poolError{msg: "minimax 账号 " + label +
			" 续期失败（refresh_token 可能已失效，需重新登录）"}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if s2, ok2 := p.byID[id]; ok2 && s2.acc != nil {
		cp := *s2.acc
		return &cp, nil
	}
	return nil, ErrNoAccount
}

// expiringSoonMs 判断 Unix 毫秒时间戳是否在 ahead 内到期。
func expiringSoonMs(expiresAtMs int64, ahead time.Duration) bool {
	if expiresAtMs <= 0 {
		return false // 无过期信息：不去续（交给 401 路径兜底）
	}
	return time.Now().Add(ahead).UnixMilli() >= expiresAtMs
}

// AcquireWithRefresh 选号 + 确保 token 有效（临期自动续期）。
func (p *Pool) AcquireWithRefresh(ctx context.Context, c *Client, o PickOptions) (*Account, error) {
	acc, err := p.Acquire(ctx, o)
	if err != nil {
		return nil, err
	}
	fresh, err := p.ensureRefresh(ctx, c, acc.ID)
	if err != nil {
		p.Release(acc.ID)
		return nil, err
	}
	return fresh, nil
}

// ForRegion 返回该区域下的可选账号数（面板/诊断用）。
func (p *Pool) ForRegion(region string) int {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, s := range p.state {
		if s.acc != nil && NormalizeRegion(s.acc.Region) == NormalizeRegion(region) {
			n++
		}
	}
	return n
}

// AvailableIDs 返回当前可用账号 ID 的有序列表（供会话粘性路由使用）。
//
// 与会话粘性（session.Router）的约定一致：返回的顺序即"分配优先级"，
// 列表里不包含冷却中/熔断中/在途已满的账号——粘性路由用它校验"绑定的号是否
// 仍然可用"，不可用就允许重新分配。
//
// model 非空时同时排除"该模型上冷却中"的账号：账号在 A 模型被上游拒绝时，
// 换 B 模型仍可用，不该因为粘性把会话钉死在 A 上。
func (p *Pool) AvailableIDs(model string) []string {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	out := make([]string, 0, len(p.state))
	for _, s := range p.state {
		if s == nil || s.acc == nil {
			continue
		}
		if s.inFlight >= p.opts.MaxPerAccount {
			continue
		}
		// 凭证失效的号不参与粘性绑定校验：让会话重新分配到活号上。
		if s.credDead {
			continue
		}
		if now.Before(s.cooldownUntil) || now.Before(s.trippedUntil) {
			continue
		}
		if model != "" && modelBlockedAt(s, model, now) {
			continue
		}
		out = append(out, s.acc.ID)
	}
	sort.Strings(out)
	return out
}

// BindableIDs 返回全部账号 ID（含冷却中的）。
//
// 用途：粘性"首次分配"时宁可把会话绑到一个暂时冷却但会恢复的号上，
// 也不要因为一粒种子缺失就退化成纯随机轮换（那样缓存必然打散）。
// 分配逻辑自身仍会用 AvailableIDs 做校验。
func (p *Pool) AllIDs() []string {
	p.reload(false)
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.state))
	for _, s := range p.state {
		if s != nil && s.acc != nil {
			out = append(out, s.acc.ID)
		}
	}
	sort.Strings(out)
	return out
}

// credFingerprint RT 指纹（判定「用户是否重新登录换了新 RT」）。
//
// 只取前 12 字节的 SHA-256 十六进制：足够区分不同 RT，又不把 RT 明文
// 带进日志/内存比较路径。用 sha256 而非直接字符串比较，是因为 RT 属于
// 长期凭据，指纹化后即便意外打出也不会泄露可用凭证。
func credFingerprint(rt string) string {
	if rt == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(rt))
	return hex.EncodeToString(sum[:12])
}

// MarkCredDead 标记账号凭证已彻底失效（续不回来，只能重新登录）。
//
// 与 MarkFailure 的区别：MarkFailure 是「暂时别用」，冷却到点就恢复；
// MarkCredDead 是「除非用户重新登录，否则永远别用」——后者才能避免
// 「每 10 分钟空转一次」的周期性失败。
func (p *Pool) MarkCredDead(id, refreshToken, reason string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.byID[id]
	if !ok {
		return
	}
	s.credDead = true
	s.credDeadRT = credFingerprint(refreshToken)
	s.credDeadReason = truncate(reason, 200)
	s.lastErr = truncate(reason, 200)
}

// ReviveCred 手动解除凭证失效标记（面板「重新登录后」或运维诊断用）。
//
// 返回是否确实解除了一个标记（便于面板提示）。
func (p *Pool) ReviveCred(id string) bool {
	if id == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.byID[id]
	if !ok || !s.credDead {
		return false
	}
	s.credDead = false
	s.credDeadRT = ""
	s.credDeadReason = ""
	s.cooldownUntil = time.Time{}
	s.coolKind = ""
	s.coolReason = ""
	s.failures = 0
	s.trippedUntil = time.Time{}
	return true
}
