// Package robot 是受限服务账号（机器人）：按审批结果幂等签发 Bifrost VK、经 outbox 撤销、
// 执行领取协议（KTD4、KTD12）。它程序化持有 Bifrost admin 凭证，员工永远拿不到供应商主密钥。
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
	// BreakerHeadroomMicros 是 VK 预算熔断值在 2 倍 grant 上限之外的固定余量（KTD4）。
	BreakerHeadroomMicros int64
	// BreakerResetDuration 不短于 grant 的最长有效期，避免周期重置让熔断失效。
	BreakerResetDuration string
	TeamPrefix           string
	RevealClaimTimeout   time.Duration
	MaxBackoff           time.Duration
	// SweepInterval 是到期与漂移清扫的间隔。
	SweepInterval time.Duration
}

// Robot 执行签发、撤销与领取。
type Robot struct {
	st    *store.Store
	admin Admin
	now   func() time.Time
	cfg   Config
	log   Logger
	locks sync.Map // grant id → *sync.Mutex，串行化同一 grant 的 Bifrost 操作
	// reported 记录本进程内已审计过的漂移问题，避免每轮清扫重复写审计。
	reported sync.Map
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
	if cfg.TeamPrefix == "" {
		cfg.TeamPrefix = "jev-dept-"
	}
	if cfg.RevealClaimTimeout <= 0 {
		cfg.RevealClaimTimeout = 30 * time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 5 * time.Minute
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = time.Minute
	}
	return &Robot{st: st, admin: admin, now: func() time.Time { return now().UTC() }, cfg: cfg, log: log}
}

func (r *Robot) lock(grantID string) func() {
	m, _ := r.locks.LoadOrStore(grantID, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (r *Robot) warn(format string, args ...any) {
	if r.log != nil {
		r.log.Warn("[robot] "+format, args...)
	}
}

// VKName 返回 grant 对应的确定性 VK 名称。
func VKName(grantID string) string { return "jev-grant-" + grantID }

// NewGrant 是审批通过时创建的 grant。
type NewGrant struct {
	ID                    string
	ApplicationID         string
	PrincipalID           string
	DepartmentID          string
	Models                []string
	BudgetPolicy          string
	AllowStrategyOverride bool
	ExpiresAt             time.Time
	LimitMicros           int64
}

// EnqueueIssue 在调用方（审批）事务中创建 grant（issuing）、预算账户与 issue_vk outbox 任务（KTD12）。
// grant 的 UNIQUE(application_id) 保证同一申请至多一个 grant。
func EnqueueIssue(ctx context.Context, tx *sql.Tx, g NewGrant, now time.Time) error {
	models, _ := json.Marshal(g.Models)
	ms := store.Millis(now)
	override := 0
	if g.AllowStrategyOverride {
		override = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO grants (id, application_id, principal_id, department_id, models_json, budget_policy,
		allow_strategy_override, status, expires_at, vk_name, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'issuing', ?, ?, ?, ?)`,
		g.ID, g.ApplicationID, g.PrincipalID, g.DepartmentID, string(models), g.BudgetPolicy, override, store.Millis(g.ExpiresAt), VKName(g.ID), ms, ms); err != nil {
		return err
	}
	limit := g.LimitMicros
	if err := ledger.CreateGrantAccount(ctx, tx, g.ID, &limit, ms); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outbox (id, kind, grant_id, status, next_attempt_at, created_at, updated_at)
		VALUES (?, 'issue_vk', ?, 'pending', ?, ?, ?)`, store.NewID(), g.ID, ms, ms, ms)
	return err
}

// spec 由 grant 计算期望的 VK 配置：按 provider 分组的 allowed_models、到期时间、预算熔断值、metadata，
// 并显式关闭内容日志（KTD4、KTD20）。
func (r *Robot) spec(g store.GrantInfo, limitMicros int64, teamID string, active bool) bifrostadmin.VKSpec {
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
	breaker := float64(2*limitMicros+r.cfg.BreakerHeadroomMicros) / 1e6
	return bifrostadmin.VKSpec{
		Name:            VKName(g.ID),
		Description:     "issued by jev robot",
		IsActive:        active,
		ExpiresAt:       g.ExpiresAt.UTC().Truncate(time.Second),
		TeamID:          teamID,
		ProviderConfigs: pcs,
		Budgets:         []bifrostadmin.Budget{{MaxLimit: breaker, ResetDuration: r.cfg.BreakerResetDuration}},
		Metadata: map[string]string{
			"jev.grant_id": g.ID, "jev.application_id": g.ApplicationID, "jev.department": g.DepartmentID,
		},
		DisableContentLogging: true,
	}
}

func (r *Robot) limit(ctx context.Context, grantID string) (int64, error) {
	var limit sql.NullInt64
	err := r.st.R.QueryRowContext(ctx, `SELECT limit_micros FROM budget_accounts WHERE id = ?`, ledger.GrantAccountID(grantID)).Scan(&limit)
	if err != nil {
		return 0, fmt.Errorf("grant %s budget account: %w", grantID, err)
	}
	return limit.Int64, nil
}

// audit 在独立事务中写一行机器人审计（用于没有伴随本地状态变更的 Bifrost 步骤）。
func (r *Robot) audit(ctx context.Context, e store.AuditEntry) {
	if e.ActorKind == "" {
		e.ActorKind, e.ActorID = store.ActorRobot, ActorID
	}
	if err := r.st.WriteTx(ctx, func(tx *sql.Tx) error { return store.InsertAudit(ctx, tx, r.now(), e) }); err != nil {
		r.warn("audit %s %s: %v", e.Action, e.ObjectID, err)
	}
}

// ProcessOutbox 执行到期的 outbox 任务；失败的任务按指数退避重排。
func (r *Robot) ProcessOutbox(ctx context.Context) (int, error) {
	rows, err := r.st.R.QueryContext(ctx, `SELECT id, kind, grant_id, attempts FROM outbox WHERE status = 'pending' AND next_attempt_at <= ?
		ORDER BY created_at LIMIT 50`, store.Millis(r.now()))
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
	err := r.st.R.QueryRowContext(ctx, `SELECT id, attempts FROM outbox WHERE kind = 'issue_vk' AND grant_id = ? AND status = 'pending'`, grantID).
		Scan(&id, &attempts)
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
	err := r.st.R.QueryRowContext(ctx, `SELECT id, attempts FROM outbox WHERE kind = 'revoke_vk' AND grant_id = ? AND status = 'pending'`, grantID).
		Scan(&id, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.runItem(ctx, id, "revoke_vk", grantID, attempts)
}

func (r *Robot) runItem(ctx context.Context, id, kind, grantID string, attempts int) error {
	var err error
	switch kind {
	case "issue_vk":
		err = r.issue(ctx, grantID)
	case "revoke_vk":
		err = r.deactivate(ctx, grantID)
	default:
		err = fmt.Errorf("unknown outbox kind %q", kind)
	}
	now := r.now()
	if err == nil {
		_, uerr := r.st.W.ExecContext(ctx, `UPDATE outbox SET status = 'done', attempts = attempts + 1, last_error = NULL, updated_at = ?
			WHERE id = ? AND status = 'pending'`, store.Millis(now), id)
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
	if _, uerr := r.st.W.ExecContext(ctx, `UPDATE outbox SET attempts = attempts + 1, next_attempt_at = ?, last_error = ?, updated_at = ?
		WHERE id = ? AND status = 'pending'`, store.Millis(now.Add(backoff)), msg, store.Millis(now), id); uerr != nil {
		r.warn("reschedule outbox %s: %v", id, uerr)
	}
	r.warn("%s for grant %s failed (attempt %d): %v", kind, grantID, attempts+1, err)
	return err
}

// Run 周期处理 outbox，并按 SweepInterval 执行到期与漂移清扫，直到 ctx 结束；先完整运行一次（KTD23）。
func (r *Robot) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var lastSweep time.Time
	for {
		if time.Since(lastSweep) >= r.cfg.SweepInterval {
			lastSweep = time.Now()
			if _, err := r.ExpireGrants(ctx); err != nil && ctx.Err() == nil {
				r.warn("expire grants: %v", err)
			}
			if _, err := r.DriftSweep(ctx); err != nil && ctx.Err() == nil {
				r.warn("drift sweep: %v", err)
			}
		}
		if _, err := r.ProcessOutbox(ctx); err != nil && ctx.Err() == nil {
			r.warn("process outbox: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
