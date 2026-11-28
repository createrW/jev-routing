// Package approval 实现分级审批（计划 003 的 KTD7、KTD8）：提额与新 Key 申请按金额逐级审批，
// 最后一级通过时在同一事务内生效（提额写覆盖记录并调高当天额度；新 Key 排入签发），没有“已通过但未生效”的中间态。
//
// 并发：每个决定在一个写事务里读申请与当前步骤，所有状态迁移都带条件（当前步骤、未决定、审批中），
// 并发或重复的决定只有一次生效，其余返回 ErrConflict。
package approval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"jevrouting/internal/ledger"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

// 申请类型。
const (
	KindQuotaIncrease = "quota_increase"
	KindNewKey        = "new_key"
)

// 申请状态。
const (
	StatusPending   = "pending"
	StatusApproved  = "approved"
	StatusRejected  = "rejected"
	StatusCancelled = "cancelled"
)

// 决定。
const (
	DecisionApprove = "approved"
	DecisionReject  = "rejected"
)

// 类型化错误；控制面据此映射 HTTP 状态。
var (
	// ErrInvalid：载荷或参数不合法（400）。
	ErrInvalid = errors.New("approval: invalid request")
	// ErrNotAIUser：申请人不是有效的 AI 用户，或 AI 使用权已被停用（403）。
	ErrNotAIUser = errors.New("approval: only active members of a department can submit requests")
	// ErrTooManyPending：审批中的申请数达到上限（429 too_many_pending）。
	ErrTooManyPending = errors.New("approval: too many pending requests")
	// ErrNoApprover：三级都没有可用的审批人（400）。
	ErrNoApprover = errors.New("approval: no approver is available for this request")
	// ErrSelfDecision：申请人不能决定自己的申请（403）。
	ErrSelfDecision = errors.New("approval: requesters cannot decide their own requests")
	// ErrNotDecider：决定人的角色与范围不匹配当前步骤（404，不暴露别的范围里的申请）。
	ErrNotDecider = errors.New("approval: this request is not waiting for your decision")
	// ErrConflict：申请状态已变化（已决定、步骤已推进、已撤回，409）。
	ErrConflict = errors.New("approval: the request has changed")
	// ErrNotYourTurn：申请还停在更低的一级，没有轮到决定人这一级（409）。
	ErrNotYourTurn = errors.New("approval: the request is waiting for an earlier level")
	// ErrReasonRequired：驳回必须填写原因（400）。
	ErrReasonRequired = errors.New("approval: a reason is required to reject")
	// ErrQuotaExtraLimit：提额后某天的增加额合计会超过上限（400）。
	ErrQuotaExtraLimit = ledger.ErrQuotaExtraLimit
)

// Config 是审批策略。
type Config struct {
	// QuotaLevels 按提额总额（每天增加额 × 天数）返回需要的审批层数（1–3）。
	QuotaLevels func(amountMicros int64) int
	// NewKeyLevels 是新 Key 申请需要的层数。
	NewKeyLevels int
	// MaxPending 是每人同时处于审批中的申请数上限。
	MaxPending int
	// MaxRaiseDays 是单次提额最长覆盖的天数；MaxExtraPerDayMicros 是单人每天的增加额合计上限。
	MaxRaiseDays         int
	MaxExtraPerDayMicros int64
	// MaxKeyValidityDays 是新 Key 的最长有效期（天）。
	MaxKeyValidityDays int
	// ModelEnabled 报告模型是否在注册表中启用（新 Key 的模型范围校验）。
	ModelEnabled func(id string) bool
	// DevMode 为 true 时才接受评测用的 allow_strategy_override。
	DevMode bool
}

// Engine 是审批引擎。
type Engine struct {
	st  *store.Store
	led *ledger.Ledger
	cfg Config
}

// New 创建审批引擎；ledger 提供额度日期与提额生效。
func New(st *store.Store, led *ledger.Ledger, cfg Config) *Engine {
	if cfg.QuotaLevels == nil {
		cfg.QuotaLevels = func(int64) int { return 1 }
	}
	if cfg.NewKeyLevels <= 0 {
		cfg.NewKeyLevels = 1
	}
	if cfg.MaxPending <= 0 {
		cfg.MaxPending = 5
	}
	if cfg.MaxRaiseDays <= 0 {
		cfg.MaxRaiseDays = 30
	}
	if cfg.MaxExtraPerDayMicros <= 0 {
		cfg.MaxExtraPerDayMicros = led.Quota().MaxExtraPerDayMicros
	}
	if cfg.MaxKeyValidityDays <= 0 {
		cfg.MaxKeyValidityDays = 30
	}
	if cfg.ModelEnabled == nil {
		cfg.ModelEnabled = func(string) bool { return true }
	}
	return &Engine{st: st, led: led, cfg: cfg}
}

// QuotaIncrease 是提额申请的载荷。
type QuotaIncrease struct {
	ExtraMicrosPerDay int64 `json:"extra_micros_per_day"`
	Days              int   `json:"days"`
}

// NewKey 是新 Key 申请的载荷。
type NewKey struct {
	Models                []string `json:"models"`
	ValidityDays          int      `json:"validity_days"`
	BudgetPolicy          string   `json:"budget_policy"`
	Purpose               string   `json:"purpose"`
	AllowStrategyOverride bool     `json:"allow_strategy_override,omitempty"`
}

// Submission 是一次提交：Kind 决定 Payload 的结构（未知字段会被拒绝）。
type Submission struct {
	Kind    string
	Payload json.RawMessage
	Reason  string
}

// Request 是一个申请及其步骤进度。
type Request struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	RequesterID   string          `json:"requester_id"`
	RequesterName string          `json:"requester_name"`
	DepartmentID  string          `json:"department_id"`
	TeamID        string          `json:"team_id,omitempty"`
	Payload       json.RawMessage `json:"payload"`
	AmountMicros  int64           `json:"amount_micros"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	CurrentStep   int             `json:"current_step"`
	TotalSteps    int             `json:"total_steps"`
	Result        json.RawMessage `json:"result,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	DecidedAt     *time.Time      `json:"decided_at,omitempty"`
	Steps         []StepState     `json:"steps"`
}

// StepState 是一步的进度。
type StepState struct {
	Step
	Decision  string     `json:"decision,omitempty"`
	DecidedBy string     `json:"decided_by,omitempty"`
	Comment   string     `json:"comment,omitempty"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

// Actor 是作出决定或提交申请的人员。
type Actor struct {
	ID, Role, DepartmentID, TeamID string
}

const (
	maxReasonChars = 2000
	maxModels      = 20
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func decodeStrict(raw json.RawMessage, v any) error {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return invalid("payload is required")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("payload: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalid("payload: unexpected data after the JSON object")
	}
	return nil
}

// validate 按白名单校验载荷，返回规范化后的载荷、金额与需要的层数。
func (e *Engine) validate(ctx context.Context, requesterID string, s Submission) (json.RawMessage, int64, int, error) {
	switch s.Kind {
	case KindQuotaIncrease:
		var p QuotaIncrease
		if err := decodeStrict(s.Payload, &p); err != nil {
			return nil, 0, 0, err
		}
		if p.ExtraMicrosPerDay <= 0 || p.ExtraMicrosPerDay > e.cfg.MaxExtraPerDayMicros {
			return nil, 0, 0, invalid("extra_micros_per_day must be within (0, %d]", e.cfg.MaxExtraPerDayMicros)
		}
		if p.Days < 1 || p.Days > e.cfg.MaxRaiseDays {
			return nil, 0, 0, invalid("days must be within [1, %d]", e.cfg.MaxRaiseDays)
		}
		if p.ExtraMicrosPerDay > math.MaxInt64/int64(p.Days) {
			return nil, 0, 0, invalid("the total amount is too large")
		}
		// 提交时就校验增加额合计上限（生效时还会再校验一次，KTD4）。
		start := e.led.Today()
		end, err := e.led.AddDays(start, p.Days-1)
		if err != nil {
			return nil, 0, 0, err
		}
		peak, err := e.led.PeakExtra(ctx, requesterID, start, end)
		if err != nil {
			return nil, 0, 0, err
		}
		if peak+p.ExtraMicrosPerDay > e.cfg.MaxExtraPerDayMicros {
			return nil, 0, 0, fmt.Errorf("%w: %d already granted on the busiest day, at most %d per day in total",
				ErrQuotaExtraLimit, peak, e.cfg.MaxExtraPerDayMicros)
		}
		amount := p.ExtraMicrosPerDay * int64(p.Days)
		b, _ := json.Marshal(p)
		return b, amount, e.cfg.QuotaLevels(amount), nil
	case KindNewKey:
		var p NewKey
		if err := decodeStrict(s.Payload, &p); err != nil {
			return nil, 0, 0, err
		}
		if len(p.Models) == 0 || len(p.Models) > maxModels {
			return nil, 0, 0, invalid("models must list 1 to %d models", maxModels)
		}
		seen := map[string]bool{}
		for _, m := range p.Models {
			if seen[m] {
				return nil, 0, 0, invalid("model %q is listed twice", m)
			}
			seen[m] = true
			if !e.cfg.ModelEnabled(m) {
				return nil, 0, 0, invalid("model %q is not an enabled model", m)
			}
		}
		if p.ValidityDays < 1 || p.ValidityDays > e.cfg.MaxKeyValidityDays {
			return nil, 0, 0, invalid("validity_days must be within [1, %d]", e.cfg.MaxKeyValidityDays)
		}
		if p.BudgetPolicy == "" {
			p.BudgetPolicy = ledger.PolicyDowngrade
		}
		if p.BudgetPolicy != ledger.PolicyDowngrade && p.BudgetPolicy != ledger.PolicyReject {
			return nil, 0, 0, invalid("budget_policy must be downgrade or reject")
		}
		p.Purpose = strings.TrimSpace(p.Purpose)
		if n := utf8.RuneCountInString(p.Purpose); n == 0 || n > maxReasonChars {
			return nil, 0, 0, invalid("purpose is required (at most %d characters)", maxReasonChars)
		}
		if p.AllowStrategyOverride && !e.cfg.DevMode {
			return nil, 0, 0, invalid("allow_strategy_override is only available in dev mode (evaluation keys)")
		}
		b, _ := json.Marshal(p)
		return b, 0, e.cfg.NewKeyLevels, nil
	}
	return nil, 0, 0, invalid("kind must be %s or %s", KindQuotaIncrease, KindNewKey)
}

// Submit 提交一个申请：校验载荷、计算金额与层数、解析审批链、检查审批中的申请数上限，
// 在一个事务里写申请、步骤与审计 approval.submit。
func (e *Engine) Submit(ctx context.Context, who Actor, s Submission) (*Request, error) {
	s.Reason = strings.TrimSpace(s.Reason)
	if n := utf8.RuneCountInString(s.Reason); n == 0 || n > maxReasonChars {
		return nil, invalid("reason is required (at most %d characters)", maxReasonChars)
	}
	payload, amount, levels, err := e.validate(ctx, who.ID, s)
	if err != nil {
		return nil, err
	}
	id := store.NewID()
	err = e.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var active, suspended int
		var dept, team sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT active, ai_suspended, department_id, team_id FROM principals WHERE id = ?`, who.ID).
			Scan(&active, &suspended, &dept, &team)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotAIUser
		}
		if err != nil {
			return err
		}
		if active != 1 || suspended == 1 || !dept.Valid {
			return ErrNotAIUser
		}
		var pending int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM approval_requests WHERE requester_id = ? AND status = 'pending'`, who.ID).Scan(&pending); err != nil {
			return err
		}
		if pending >= e.cfg.MaxPending {
			return fmt.Errorf("%w (at most %d)", ErrTooManyPending, e.cfg.MaxPending)
		}
		steps, err := resolveChain(ctx, tx, requester{ID: who.ID, DepartmentID: dept.String, TeamID: team.String}, levels)
		if err != nil {
			return err
		}
		now := store.Millis(e.now())
		if _, err := tx.ExecContext(ctx, `INSERT INTO approval_requests (id, kind, requester_id, department_id, team_id, payload_json, amount_micros,
			reason, status, current_step, total_steps, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)`,
			id, s.Kind, who.ID, dept.String, nullStr(team.String), string(payload), amount, s.Reason, len(steps), now, now); err != nil {
			return err
		}
		for _, st := range steps {
			if _, err := tx.ExecContext(ctx, `INSERT INTO approval_steps (request_id, step_no, level, scope_kind, scope_id) VALUES (?, ?, ?, ?, ?)`,
				id, st.No, st.Level, st.ScopeKind, nullStr(st.ScopeID)); err != nil {
				return err
			}
		}
		return store.InsertAudit(ctx, tx, e.now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: who.ID, Action: "approval.submit",
			ObjectType: "approval_request", ObjectID: id, AfterState: StatusPending, Reason: s.Reason,
			Details: map[string]any{"kind": s.Kind, "amount_micros": amount, "levels": levels, "steps": steps}})
	})
	if err != nil {
		return nil, err
	}
	return e.Get(ctx, id)
}

func (e *Engine) now() time.Time { return e.st.Now() }

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// DecideResult 是一次决定的结果。IssueGrantID 非空时表示生效时排入了新 Key 的签发，调用方在提交后触发即时签发。
type DecideResult struct {
	Request      *Request
	IssueGrantID string
}

// Decide 对申请的当前步骤作出决定（KTD7、KTD8）：
//   - expectedStep 非空时必须等于当前步骤（防止“看着第一步、点在第二步上”）；
//   - 决定人不能是申请人，角色与范围必须匹配当前步骤；
//   - 驳回必须填写原因并结束申请；通过且是最后一步时，在同一事务里调用生效逻辑，再置为已通过；否则推进到下一步；
//   - 每一步写审计；任何条件更新失败都返回 ErrConflict。生效失败时整个决定回滚，申请仍停在最后一步。
func (e *Engine) Decide(ctx context.Context, who Actor, requestID, decision, comment string, expectedStep *int) (*DecideResult, error) {
	comment = strings.TrimSpace(comment)
	if utf8.RuneCountInString(comment) > maxReasonChars {
		return nil, invalid("comment is at most %d characters", maxReasonChars)
	}
	switch decision {
	case DecisionApprove:
	case DecisionReject:
		if comment == "" {
			return nil, ErrReasonRequired
		}
	default:
		return nil, invalid("decision must be approved or rejected")
	}
	var res DecideResult
	err := e.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var kind, requesterID, status, payload string
		var current, total int
		err := tx.QueryRowContext(ctx, `SELECT kind, requester_id, status, current_step, total_steps, payload_json FROM approval_requests WHERE id = ?`,
			requestID).Scan(&kind, &requesterID, &status, &current, &total, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		steps, err := loadSteps(ctx, tx, requestID)
		if err != nil {
			return err
		}
		if current >= len(steps) {
			return fmt.Errorf("approval: request %s has no step %d", requestID, current)
		}
		if who.ID == requesterID {
			return ErrSelfDecision
		}
		// 决定人能决定这个申请的任何一步，才算“看得见”它；否则 404，不暴露别的范围里的申请。
		eligible := false
		for _, st := range steps {
			eligible = eligible || canDecide(who, st.Level, st.ScopeKind, st.ScopeID)
		}
		if !eligible {
			return ErrNotDecider
		}
		// 看得见但已经结束、步骤已推进（双击、并发决定），或者还没轮到他：409。
		if status != StatusPending || (expectedStep != nil && *expectedStep != current) {
			return ErrConflict
		}
		cur := steps[current]
		if !canDecide(who, cur.Level, cur.ScopeKind, cur.ScopeID) {
			return ErrNotYourTurn
		}
		level, scopeKind, scopeID := cur.Level, cur.ScopeKind, sql.NullString{String: cur.ScopeID, Valid: cur.ScopeID != ""}
		now := e.now()
		nowMs := store.Millis(now)
		r, err := tx.ExecContext(ctx, `UPDATE approval_steps SET decision = ?, decided_by = ?, comment = ?, decided_at = ?
			WHERE request_id = ? AND step_no = ? AND decision IS NULL`, decision, who.ID, nullStr(comment), nowMs, requestID, current)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n != 1 {
			return ErrConflict
		}
		audit := func(action, before, after string, details map[string]any) error {
			return store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: who.ID, Action: action,
				ObjectType: "approval_request", ObjectID: requestID, BeforeState: before, AfterState: after, Reason: comment, Details: details})
		}
		step := map[string]any{"step_no": current, "level": level, "scope_kind": scopeKind, "scope_id": scopeID.String}
		switch {
		case decision == DecisionReject:
			if err := e.finish(ctx, tx, requestID, current, StatusRejected, nil, nowMs); err != nil {
				return err
			}
			return audit("approval.reject", StatusPending, StatusRejected, step)
		case current+1 < total:
			r, err := tx.ExecContext(ctx, `UPDATE approval_requests SET current_step = current_step + 1, updated_at = ?
				WHERE id = ? AND status = 'pending' AND current_step = ?`, nowMs, requestID, current)
			if err != nil {
				return err
			}
			if n, _ := r.RowsAffected(); n != 1 {
				return ErrConflict
			}
			return audit("approval.approve", StatusPending, StatusPending, step)
		default:
			result, grantID, err := e.apply(ctx, tx, requestID, kind, requesterID, payload)
			if err != nil {
				return err
			}
			if err := e.finish(ctx, tx, requestID, current, StatusApproved, result, nowMs); err != nil {
				return err
			}
			res.IssueGrantID = grantID
			if err := audit("approval.approve", StatusPending, StatusApproved, step); err != nil {
				return err
			}
			var details map[string]any
			_ = json.Unmarshal(result, &details)
			return store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorSystem, ActorID: "approval", Action: "approval.apply",
				ObjectType: "approval_request", ObjectID: requestID, AfterState: StatusApproved, Details: details})
		}
	})
	if err != nil {
		return nil, err
	}
	req, err := e.Get(ctx, requestID)
	if err != nil {
		return nil, err
	}
	res.Request = req
	return &res, nil
}

// finish 以条件更新结束申请（当前步骤与状态都必须没变）。
func (e *Engine) finish(ctx context.Context, tx *sql.Tx, id string, current int, status string, result json.RawMessage, nowMs int64) error {
	var res any
	if result != nil {
		res = string(result)
	}
	r, err := tx.ExecContext(ctx, `UPDATE approval_requests SET status = ?, result_json = ?, decided_at = ?, updated_at = ?
		WHERE id = ? AND status = 'pending' AND current_step = ?`, status, res, nowMs, nowMs, id, current)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return ErrConflict
	}
	return nil
}

// canDecide 报告决定人的角色与范围是否匹配这一步（不检查是否是申请人）。
func canDecide(who Actor, level int, scopeKind, scopeID string) bool {
	if who.Role != levelRole[level] {
		return false
	}
	switch scopeKind {
	case ScopeTeam:
		return who.TeamID != "" && who.TeamID == scopeID
	case ScopeDepartment:
		return who.DepartmentID != "" && who.DepartmentID == scopeID
	case ScopeEnterprise:
		return true
	}
	return false
}

// applyHook 只在测试中设置：在生效之前注入失败，验证整个决定回滚。
var applyHook func(kind string) error

// apply 是最后一级通过时的生效逻辑（KTD8）：提额写覆盖记录并调高当天额度；新 Key 排入签发。
func (e *Engine) apply(ctx context.Context, tx *sql.Tx, requestID, kind, requesterID, payload string) (json.RawMessage, string, error) {
	if applyHook != nil {
		if err := applyHook(kind); err != nil {
			return nil, "", err
		}
	}
	switch kind {
	case KindQuotaIncrease:
		var p QuotaIncrease
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			return nil, "", err
		}
		start := e.led.Today()
		end, err := e.led.AddDays(start, p.Days-1)
		if err != nil {
			return nil, "", err
		}
		overrideID := store.NewID()
		if _, err := e.led.ApplyQuotaOverride(ctx, tx, ledger.QuotaOverride{ID: overrideID, PrincipalID: requesterID, ApprovalRequestID: requestID,
			ExtraMicrosPerDay: p.ExtraMicrosPerDay, StartDay: start, EndDay: end}); err != nil {
			return nil, "", err
		}
		b, _ := json.Marshal(map[string]any{"override_id": overrideID, "extra_micros_per_day": p.ExtraMicrosPerDay, "start_day": start, "end_day": end})
		return b, "", nil
	case KindNewKey:
		var p NewKey
		if err := json.Unmarshal([]byte(payload), &p); err != nil {
			return nil, "", err
		}
		var dept string
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(department_id, '') FROM principals WHERE id = ? AND active = 1 AND ai_suspended = 0`,
			requesterID).Scan(&dept); err != nil || dept == "" {
			// 申请人在审批期间离开了组织、失去部门或被停用：不签发，审批人可以驳回这个申请。
			return nil, "", fmt.Errorf("%w: the requester is no longer an active member of a department", ErrNotAIUser)
		}
		grantID := store.NewID()
		now := e.now()
		expires := now.Add(time.Duration(p.ValidityDays) * 24 * time.Hour)
		if err := robot.EnqueueIssue(ctx, tx, robot.NewGrant{ID: grantID, Kind: robot.KindApplied, ApprovalRequestID: requestID,
			PrincipalID: requesterID, DepartmentID: dept, Models: p.Models, BudgetPolicy: p.BudgetPolicy,
			AllowStrategyOverride: p.AllowStrategyOverride, ExpiresAt: expires}, now); err != nil {
			return nil, "", err
		}
		b, _ := json.Marshal(map[string]any{"grant_id": grantID, "expires_at": expires.Format(time.RFC3339)})
		return b, grantID, nil
	}
	return nil, "", fmt.Errorf("approval: unknown kind %q", kind)
}

// Cancel 撤回自己仍在审批中的申请（R15）：不是申请人返回 store.ErrNotFound；已经结束返回 ErrConflict。
func (e *Engine) Cancel(ctx context.Context, who Actor, requestID string) (*Request, error) {
	err := e.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var requesterID, status string
		var current int
		err := tx.QueryRowContext(ctx, `SELECT requester_id, status, current_step FROM approval_requests WHERE id = ?`, requestID).Scan(&requesterID, &status, &current)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && requesterID != who.ID) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != StatusPending {
			return ErrConflict
		}
		now := e.now()
		if err := e.finish(ctx, tx, requestID, current, StatusCancelled, nil, store.Millis(now)); err != nil {
			return err
		}
		return store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: who.ID, Action: "approval.cancel",
			ObjectType: "approval_request", ObjectID: requestID, BeforeState: StatusPending, AfterState: StatusCancelled})
	})
	if err != nil {
		return nil, err
	}
	return e.Get(ctx, requestID)
}
