// Package robot 是受限服务账号（机器人）：自动为 AI 用户开通默认 Key、按审批结果幂等签发 Bifrost VK、
// 经 outbox 撤销与回收、让 Key 的所有者查看自己的 Key（KTD4、KTD12，计划 003 的 KTD5、KTD6）。
// 它程序化持有 Bifrost admin 凭证，员工永远拿不到供应商主密钥。
package robot

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/ledger"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/store"
)

// ActorID 是机器人在审计中的身份（actor_kind=robot）。
const ActorID = "robot"

// Admin 是机器人需要的 Bifrost admin 能力（便于用 fake 测试）。
type Admin interface {
	EnsureTeam(ctx context.Context, name string) (string, error)
	CreateVirtualKey(ctx context.Context, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error)
	FindVirtualKeyByName(ctx context.Context, name string) (bifrostadmin.VirtualKey, bool, error)
	GetVirtualKey(ctx context.Context, id string) (bifrostadmin.VirtualKey, error)
	UpdateVirtualKey(ctx context.Context, existing bifrostadmin.VirtualKey, spec bifrostadmin.VKSpec) (bifrostadmin.VirtualKey, error)
	SetActive(ctx context.Context, id string, active bool) error
}

// Logger 是机器人使用的日志接口。
type Logger interface {
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Config 配置机器人。
type Config struct {
	// BreakerHeadroomMicros 是 VK 预算熔断值之外的固定余量（KTD4）。
	BreakerHeadroomMicros int64
	// BreakerResetDuration 是有上限的 v0.2 grant 的熔断重置周期：不短于 grant 的最长有效期，避免周期重置让熔断失效。
	BreakerResetDuration string
	// DailyBreakerMicros 是不设上限的 Key（默认 Key 与申请所得的 Key）每天的熔断值，按 1d 重置（计划 003 的 KTD5）。
	// 由启动程序按“3 × (基础额度 + 单日增加额上限)”计算：Bifrost 的重置时刻与企业日界不对齐，3 倍保证不误触发。
	DailyBreakerMicros int64
	TeamPrefix         string
	MaxBackoff         time.Duration
	// OutboxLease 是 outbox 任务认领的租约：超过它仍未完成的认领可以被接管（进程崩溃后的恢复）。
	OutboxLease time.Duration
	// SweepInterval 是到期、开通与漂移清扫的间隔。
	SweepInterval time.Duration
	// Provision 是默认 Key 的自动开通策略；DefaultModels 为空时不自动开通（测试与 v0.2 兼容）。
	Provision ProvisionConfig
	// RevealPerMinute 是每人每分钟查看 Key 的次数上限（KTD6），默认 10。
	RevealPerMinute int
}

// Robot 执行开通、签发、撤销与查看。
type Robot struct {
	st    *store.Store
	admin Admin
	now   func() time.Time
	cfg   Config
	log   Logger
	locks keyLocks // 串行化同一 grant 的 Bifrost 操作；用完即回收
	// reported 记录本进程内已审计过的漂移问题，避免每轮清扫重复写审计。
	reported sync.Map
	reveals  *ratelimit.Limiter
	// revealDenials 让被限频的查看每人每分钟只写一条审计（评审 #9）。
	revealDenials *ratelimit.Limiter
	// status 是后台循环的最近结果（开发者看板与就绪检查，计划 003 的 KTD11）。
	statusMu sync.Mutex
	status   loopStatus
}

// loopStatus 是后台循环的最近结果。
type loopStatus struct {
	LastLoop      time.Time
	LastSweep     time.Time
	LastProvision ProvisionReport
	ProvisionErr  string
	LastDrift     SweepReport
	DriftErr      string
	Running       bool
}

func (r *Robot) updateStatus(f func(*loopStatus)) {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	f(&r.status)
}

// Status 是机器人的只读状态（开发者看板）。
type Status struct {
	Running       bool            `json:"running"`
	LastLoopAt    *time.Time      `json:"last_loop_at"`
	LastSweepAt   *time.Time      `json:"last_sweep_at"`
	LastProvision ProvisionCounts `json:"last_provision"`
	ProvisionErr  string          `json:"provision_error,omitempty"`
	LastDrift     SweepReport     `json:"last_drift"`
	DriftErr      string          `json:"drift_error,omitempty"`
	// Pending 是各类待处理任务数；OldestPendingSeconds 是最旧任务已等待的秒数；Failing 是至少失败过一次的待处理任务数。
	Pending              map[string]int `json:"pending"`
	OldestPendingSeconds int64          `json:"oldest_pending_seconds"`
	Failing              int            `json:"failing"`
}

// ProvisionCounts 是一轮开通与回收的数量。
type ProvisionCounts struct {
	Issued  int `json:"issued"`
	Revoked int `json:"revoked"`
}

// Running 报告后台循环是否在运行（就绪检查）。
func (r *Robot) Running() bool {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	return r.status.Running
}

// LastLoop 返回后台循环最近一次运行的时刻（还没运行过时为零值），供就绪检查使用。
func (r *Robot) LastLoop() time.Time {
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	return r.status.LastLoop
}

// Status 返回后台循环的最近结果与队列情况（只读）。
func (r *Robot) Status(ctx context.Context) (Status, error) {
	r.statusMu.Lock()
	ls := r.status
	r.statusMu.Unlock()
	out := Status{Running: ls.Running, LastProvision: ProvisionCounts{Issued: len(ls.LastProvision.Issued), Revoked: len(ls.LastProvision.Revoked)},
		ProvisionErr: ls.ProvisionErr, LastDrift: ls.LastDrift, DriftErr: ls.DriftErr, Pending: map[string]int{"issue_vk": 0, "revoke_vk": 0}}
	if !ls.LastLoop.IsZero() {
		t := ls.LastLoop
		out.LastLoopAt = &t
	}
	if !ls.LastSweep.IsZero() {
		t := ls.LastSweep
		out.LastSweepAt = &t
	}
	rows, err := r.st.R.QueryContext(ctx, `SELECT kind, count(*), coalesce(min(created_at), 0), coalesce(sum(attempts > 0), 0)
		FROM outbox WHERE status = 'pending' GROUP BY kind`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	oldest := int64(0)
	for rows.Next() {
		var kind string
		var n, failing int
		var created int64
		if err := rows.Scan(&kind, &n, &created, &failing); err != nil {
			return out, err
		}
		out.Pending[kind] = n
		out.Failing += failing
		if created > 0 && (oldest == 0 || created < oldest) {
			oldest = created
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if oldest > 0 {
		out.OldestPendingSeconds = int64(r.now().Sub(store.FromMillis(oldest)).Seconds())
	}
	return out, nil
}

// New 创建机器人。
func New(st *store.Store, admin Admin, now func() time.Time, cfg Config, log Logger) *Robot {
	if now == nil {
		now = time.Now
	}
	if cfg.BreakerHeadroomMicros <= 0 {
		cfg.BreakerHeadroomMicros = 1_000_000
	}
	if cfg.BreakerResetDuration == "" {
		cfg.BreakerResetDuration = "1Y"
	}
	if cfg.DailyBreakerMicros <= 0 {
		cfg.DailyBreakerMicros = 3*(25_000_000+200_000_000) + cfg.BreakerHeadroomMicros
	}
	if cfg.TeamPrefix == "" {
		cfg.TeamPrefix = "jev-dept-"
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 5 * time.Minute
	}
	if cfg.OutboxLease <= 0 {
		cfg.OutboxLease = 2 * time.Minute
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = time.Minute
	}
	if cfg.RevealPerMinute <= 0 {
		cfg.RevealPerMinute = 10
	}
	utc := func() time.Time { return now().UTC() }
	return &Robot{st: st, admin: admin, now: utc, cfg: cfg, log: log, locks: keyLocks{m: map[string]*keyLock{}},
		reveals: ratelimit.New(cfg.RevealPerMinute, time.Minute, utc), revealDenials: ratelimit.New(1, time.Minute, utc)}
}

// keyLocks 是按 grant 的互斥锁表，引用计数归零时删除，表的大小随并发中的 grant 数而不是历史 grant 数增长（KTD15）。
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	mu   sync.Mutex
	refs int
}

func (k *keyLocks) lock(id string) func() {
	k.mu.Lock()
	l := k.m[id]
	if l == nil {
		l = &keyLock{}
		k.m[id] = l
	}
	l.refs++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(k.m, id)
		}
		k.mu.Unlock()
	}
}

func (k *keyLocks) size() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.m)
}

func (r *Robot) lock(grantID string) func() { return r.locks.lock(grantID) }

func (r *Robot) warn(format string, args ...any) {
	if r.log != nil {
		r.log.Warn("[robot] "+format, args...)
	}
}

// VKName 返回 grant 对应的确定性 VK 名称。
func VKName(grantID string) string { return "jev-grant-" + grantID }

// Key 的种类（计划 003 的 KTD5）。
const (
	KindDefault = "default"
	KindApplied = "applied"
)

// NewGrant 是要签发的 grant：自动开通的默认 Key，或审批通过所得的 Key。
type NewGrant struct {
	ID   string
	Kind string
	// 来源：v0.2 的申请（ApplicationID）、v0.3 的审批申请（ApprovalRequestID）或被换发的旧 Key（RotatedFrom）。
	// 申请所得的 Key 至少要有一个来源（数据库约束）。
	ApplicationID         string
	ApprovalRequestID     string
	RotatedFrom           string
	PrincipalID           string
	DepartmentID          string
	Models                []string
	BudgetPolicy          string
	AllowStrategyOverride bool
	ExpiresAt             time.Time
	// LimitMicros 为 nil 表示授权账户不设上限：每日额度是按人封顶的唯一手段。
	LimitMicros *int64
}

// EnqueueIssue 在调用方事务中创建 grant（issuing）、预算账户与 issue_vk outbox 任务（KTD12）。
// grant 的 UNIQUE(application_id)、UNIQUE(approval_request_id) 与“每人最多一个存活的默认 Key”的部分唯一索引
// 保证同一来源至多一个 grant。
func EnqueueIssue(ctx context.Context, tx *sql.Tx, g NewGrant, now time.Time) error {
	if g.Kind == "" {
		g.Kind = KindApplied
	}
	models, _ := json.Marshal(g.Models)
	ms := store.Millis(now)
	override := 0
	if g.AllowStrategyOverride {
		override = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO grants (id, kind, application_id, approval_request_id, rotated_from, principal_id, department_id,
		models_json, budget_policy, allow_strategy_override, status, expires_at, vk_name, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'issuing', ?, ?, ?, ?)`,
		g.ID, g.Kind, nullStr(g.ApplicationID), nullStr(g.ApprovalRequestID), nullStr(g.RotatedFrom), g.PrincipalID, g.DepartmentID,
		string(models), g.BudgetPolicy, override, store.Millis(g.ExpiresAt), VKName(g.ID), ms, ms); err != nil {
		return err
	}
	if err := ledger.CreateGrantAccount(ctx, tx, g.ID, g.LimitMicros, ms); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, kind, grant_id, status, next_attempt_at, created_at, updated_at)
		VALUES (?, 'issue_vk', ?, 'pending', ?, ?, ?)`, store.NewID(), g.ID, ms, ms, ms)
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// spec 由 grant 计算期望的 VK 配置：按 provider 分组的 allowed_models、到期时间、预算熔断值、metadata，
// 并显式关闭内容日志（KTD4、KTD20）。熔断值：有上限的 grant 为 2 × 上限 + 余量，周期不短于最长有效期；
// 不设上限的 grant 为每天的熔断值，按 1d 重置（计划 003 的 KTD5）。
func (r *Robot) spec(g store.GrantInfo, limitMicros *int64, teamID string, active bool) bifrostadmin.VKSpec {
	byProvider := map[string][]string{}
	for _, id := range g.Models {
		provider, name, ok := strings.Cut(id, "/")
		if ok {
			byProvider[provider] = append(byProvider[provider], name)
		}
	}
	providers := make([]string, 0, len(byProvider))
	for p := range byProvider {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	pcs := make([]bifrostadmin.ProviderConfig, 0, len(providers))
	for _, p := range providers {
		names := byProvider[p]
		sort.Strings(names)
		pcs = append(pcs, bifrostadmin.ProviderConfig{Provider: p, Weight: 1, AllowedModels: names, KeyIDs: []string{"*"}})
	}
	budget := bifrostadmin.Budget{MaxLimit: float64(r.cfg.DailyBreakerMicros) / 1e6, ResetDuration: "1d"}
	if limitMicros != nil {
		budget = bifrostadmin.Budget{MaxLimit: float64(2**limitMicros+r.cfg.BreakerHeadroomMicros) / 1e6, ResetDuration: r.cfg.BreakerResetDuration}
	}
	meta := map[string]string{"jev.grant_id": g.ID, "jev.kind": g.Kind, "jev.department": g.DepartmentID}
	if g.ApplicationID != "" {
		meta["jev.application_id"] = g.ApplicationID
	}
	if g.ApprovalRequestID != "" {
		meta["jev.approval_request_id"] = g.ApprovalRequestID
	}
	return bifrostadmin.VKSpec{
		Name:                  VKName(g.ID),
		Description:           "issued by jev robot",
		IsActive:              active,
		ExpiresAt:             g.ExpiresAt.UTC().Truncate(time.Second),
		TeamID:                teamID,
		ProviderConfigs:       pcs,
		Budgets:               []bifrostadmin.Budget{budget},
		Metadata:              meta,
		DisableContentLogging: true,
	}
}

// limit 返回 grant 账户的上限（nil 表示不设上限）。
func (r *Robot) limit(ctx context.Context, grantID string) (*int64, error) {
	var limit sql.NullInt64
	err := r.st.R.QueryRowContext(ctx, `SELECT limit_micros FROM budget_accounts WHERE id = ?`, ledger.GrantAccountID(grantID)).Scan(&limit)
	if err != nil {
		return nil, fmt.Errorf("grant %s budget account: %w", grantID, err)
	}
	if !limit.Valid {
		return nil, nil
	}
	return &limit.Int64, nil
}

// audit 在独立事务中写一行机器人审计（用于没有伴随本地状态变更的 Bifrost 步骤）。
func (r *Robot) audit(ctx context.Context, e store.AuditEntry) {
	if err := r.auditErr(ctx, e); err != nil {
		r.warn("audit %s %s: %v", e.Action, e.ObjectID, err)
	}
}

// auditErr 写审计并返回错误；敏感操作（如 Key reveal）须据此 fail-closed。
func (r *Robot) auditErr(ctx context.Context, e store.AuditEntry) error {
	if e.ActorKind == "" {
		e.ActorKind, e.ActorID = store.ActorRobot, ActorID
	}
	return r.st.WriteTx(ctx, func(tx *sql.Tx) error { return store.InsertAudit(ctx, tx, r.now(), e) })
}

// ProcessOutbox 执行到期的 outbox 任务；失败的任务按指数退避重排。每个任务先认领再处理：
// 后台循环与同步的 IssueNow / RevokeNow 不会同时处理同一个任务（KTD15，修复撤销后重复写“VK 已停用”审计）。
func (r *Robot) ProcessOutbox(ctx context.Context) (int, error) {
	rows, err := r.st.R.QueryContext(ctx, `SELECT id, kind, grant_id, attempts FROM outbox WHERE status = 'pending' AND next_attempt_at <= ?
		AND (claim_token IS NULL OR claimed_at <= ?) ORDER BY created_at LIMIT 50`, store.Millis(r.now()), store.Millis(r.now().Add(-r.cfg.OutboxLease)))
	if err != nil {
		return 0, err
	}
	type item struct {
		id, kind, grant string
		attempts        int
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.grant, &it.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	done := 0
	for _, it := range items {
		if r.runItem(ctx, it.id, it.kind, it.grant, it.attempts) == nil {
			done++
		}
	}
	return done, nil
}

// IssueNow 在审批提交后同步尝试签发一次；失败时任务留在 outbox，由后台循环重试。
func (r *Robot) IssueNow(ctx context.Context, grantID string) error {
	var id string
	var attempts int
	err := r.st.R.QueryRowContext(ctx, `SELECT id, attempts FROM outbox WHERE kind = 'issue_vk' AND grant_id = ? AND status = 'pending'
		AND (claim_token IS NULL OR claimed_at <= ?)`, grantID, store.Millis(r.now().Add(-r.cfg.OutboxLease))).Scan(&id, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.runItem(ctx, id, "issue_vk", grantID, attempts)
}

// RevokeNow 在撤销提交后同步尝试停用 VK 一次。
func (r *Robot) RevokeNow(ctx context.Context, grantID string) error {
	var id string
	var attempts int
	err := r.st.R.QueryRowContext(ctx, `SELECT id, attempts FROM outbox WHERE kind = 'revoke_vk' AND grant_id = ? AND status = 'pending'
		AND (claim_token IS NULL OR claimed_at <= ?)`, grantID, store.Millis(r.now().Add(-r.cfg.OutboxLease))).Scan(&id, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.runItem(ctx, id, "revoke_vk", grantID, attempts)
}

// claim 以条件更新认领 outbox 任务：只有未被认领或认领已过租约的待处理任务才能被认领。返回认领令牌，空表示没认领到。
func (r *Robot) claim(ctx context.Context, id string) (string, error) {
	token := store.NewID()
	now := r.now()
	res, err := r.st.W.ExecContext(ctx, `UPDATE outbox SET claim_token = ?, claimed_at = ?, updated_at = ?
		WHERE id = ? AND status = 'pending' AND (claim_token IS NULL OR claimed_at <= ?)`,
		token, store.Millis(now), store.Millis(now), id, store.Millis(now.Add(-r.cfg.OutboxLease)))
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return "", nil
	}
	return token, nil
}

// runItem 认领并执行一个 outbox 任务；任务正被别人处理时直接返回（不算失败）。
// 完成与重排只更新自己认领的行，并释放认领。
func (r *Robot) runItem(ctx context.Context, id, kind, grantID string, attempts int) error {
	token, err := r.claim(ctx, id)
	if err != nil {
		return err
	}
	if token == "" {
		return nil
	}
	switch kind {
	case "issue_vk":
		err = r.issue(ctx, grantID)
	case "revoke_vk":
		err = r.deactivate(ctx, grantID)
	default:
		err = fmt.Errorf("unknown outbox kind %q", kind)
	}
	now := r.now()
	// 任务结束后的状态写回不受调用方 context 取消的影响，否则认领会一直挂到租约过期。
	wctx := context.WithoutCancel(ctx)
	if err == nil {
		_, uerr := r.st.W.ExecContext(wctx, `UPDATE outbox SET status = 'done', attempts = attempts + 1, last_error = NULL, claim_token = NULL,
			claimed_at = NULL, updated_at = ? WHERE id = ? AND status = 'pending' AND claim_token = ?`, store.Millis(now), id, token)
		return uerr
	}
	backoff := time.Second << min(attempts, 16)
	if backoff > r.cfg.MaxBackoff || backoff <= 0 {
		backoff = r.cfg.MaxBackoff
	}
	msg := err.Error()
	if len(msg) > 500 {
		msg = msg[:500]
	}
	if _, uerr := r.st.W.ExecContext(wctx, `UPDATE outbox SET attempts = attempts + 1, next_attempt_at = ?, last_error = ?, claim_token = NULL,
		claimed_at = NULL, updated_at = ? WHERE id = ? AND status = 'pending' AND claim_token = ?`, store.Millis(now.Add(backoff)), msg, store.Millis(now), id, token); uerr != nil {
		r.warn("reschedule outbox %s: %v", id, uerr)
	}
	r.warn("%s for grant %s failed (attempt %d): %v", kind, grantID, attempts+1, err)
	return err
}

// Run 周期处理 outbox，并按 SweepInterval 依次执行“到期 → 自动开通与回收 → 处理队列 → 漂移清扫”，直到 ctx 结束；
// 先完整运行一次（KTD23）。先处理队列再查漂移：正常到期与撤销的 Key 由队列停用，不会被误报为漂移（KTD15）。
func (r *Robot) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	r.updateStatus(func(s *loopStatus) { s.Running = true })
	defer r.updateStatus(func(s *loopStatus) { s.Running = false })
	var lastSweep time.Time
	for {
		sweep := time.Since(lastSweep) >= r.cfg.SweepInterval
		if sweep {
			lastSweep = time.Now()
			if _, err := r.ExpireGrants(ctx); err != nil && ctx.Err() == nil {
				r.warn("expire grants: %v", err)
			}
			rep, err := r.Provision(ctx)
			if err != nil && ctx.Err() == nil {
				r.warn("provision: %v", err)
			}
			r.updateStatus(func(s *loopStatus) {
				s.LastProvision, s.ProvisionErr = rep, errString(err)
			})
		}
		if _, err := r.ProcessOutbox(ctx); err != nil && ctx.Err() == nil {
			r.warn("process outbox: %v", err)
		}
		if sweep {
			rep, err := r.DriftSweep(ctx)
			if err != nil && ctx.Err() == nil {
				r.warn("drift sweep: %v", err)
			}
			now := r.now()
			r.updateStatus(func(s *loopStatus) { s.LastDrift, s.DriftErr, s.LastSweep = rep, errString(err), now })
		}
		now := r.now()
		r.updateStatus(func(s *loopStatus) { s.LastLoop = now })
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
