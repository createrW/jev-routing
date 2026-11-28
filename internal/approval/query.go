package approval

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"jevrouting/internal/store"
)

const requestCols = `r.id, r.kind, r.requester_id, coalesce(p.name, r.requester_id), r.department_id, coalesce(r.team_id, ''), r.payload_json,
	r.amount_micros, r.reason, r.status, r.current_step, r.total_steps, coalesce(r.result_json, ''), r.created_at, r.updated_at, r.decided_at`

const requestFrom = ` FROM approval_requests r LEFT JOIN principals p ON p.id = r.requester_id`

func scanRequest(row interface{ Scan(...any) error }) (*Request, error) {
	var r Request
	var payload, result string
	var created, updated int64
	var decided sql.NullInt64
	if err := row.Scan(&r.ID, &r.Kind, &r.RequesterID, &r.RequesterName, &r.DepartmentID, &r.TeamID, &payload, &r.AmountMicros, &r.Reason,
		&r.Status, &r.CurrentStep, &r.TotalSteps, &result, &created, &updated, &decided); err != nil {
		return nil, err
	}
	r.Payload = json.RawMessage(payload)
	if result != "" {
		r.Result = json.RawMessage(result)
	}
	r.CreatedAt, r.UpdatedAt = store.FromMillis(created), store.FromMillis(updated)
	if decided.Valid {
		t := store.FromMillis(decided.Int64)
		r.DecidedAt = &t
	}
	return &r, nil
}

func loadSteps(ctx context.Context, q queryer, requestID string) ([]StepState, error) {
	rows, err := q.QueryContext(ctx, `SELECT step_no, level, scope_kind, coalesce(scope_id, ''), coalesce(decision, ''), coalesce(decided_by, ''),
		coalesce(comment, ''), decided_at FROM approval_steps WHERE request_id = ? ORDER BY step_no`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StepState
	for rows.Next() {
		var s StepState
		var decided sql.NullInt64
		if err := rows.Scan(&s.No, &s.Level, &s.ScopeKind, &s.ScopeID, &s.Decision, &s.DecidedBy, &s.Comment, &decided); err != nil {
			return nil, err
		}
		if decided.Valid {
			t := store.FromMillis(decided.Int64)
			s.DecidedAt = &t
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Get 读取一个申请及其步骤（不做权限检查，调用方用 CanView 判断）。
func (e *Engine) Get(ctx context.Context, id string) (*Request, error) {
	r, err := scanRequest(e.st.R.QueryRowContext(ctx, `SELECT `+requestCols+requestFrom+` WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if r.Steps, err = loadSteps(ctx, e.st.R, id); err != nil {
		return nil, err
	}
	return r, nil
}

// CanView 报告人员能否看到这个申请：申请人本人，或者能决定其中任何一步的审批人。
func CanView(who Actor, r *Request) bool {
	if who.ID == r.RequesterID {
		return true
	}
	for _, s := range r.Steps {
		if canDecide(who, s.Level, s.ScopeKind, s.ScopeID) {
			return true
		}
	}
	return false
}

// CanDecideNow 报告人员现在能否决定这个申请（审批中、轮到他这一级、不是申请人）。
func CanDecideNow(who Actor, r *Request) bool {
	if r.Status != StatusPending || who.ID == r.RequesterID || r.CurrentStep >= len(r.Steps) {
		return false
	}
	s := r.Steps[r.CurrentStep]
	return canDecide(who, s.Level, s.ScopeKind, s.ScopeID)
}

func (e *Engine) list(ctx context.Context, where string, args []any, limit int) ([]*Request, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := e.st.R.QueryContext(ctx, `SELECT `+requestCols+requestFrom+where+` ORDER BY r.created_at DESC, r.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	var out []*Request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, r := range out {
		if r.Steps, err = loadSteps(ctx, e.st.R, r.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListMine 返回申请人自己的申请（最新的在前），status 为空表示全部。
func (e *Engine) ListMine(ctx context.Context, requesterID, status string, limit int) ([]*Request, error) {
	where, args := ` WHERE r.requester_id = ?`, []any{requesterID}
	if status != "" {
		where += ` AND r.status = ?`
		args = append(args, status)
	}
	return e.list(ctx, where, args, limit)
}

// ListPending 返回现在等待这个人决定的申请：当前步骤的层级与范围匹配，且申请人不是他自己。
func (e *Engine) ListPending(ctx context.Context, who Actor, limit int) ([]*Request, error) {
	level := 0
	for lv, role := range levelRole {
		if role == who.Role {
			level = lv
		}
	}
	if level == 0 {
		return nil, nil
	}
	where := ` JOIN approval_steps s ON s.request_id = r.id AND s.step_no = r.current_step
		WHERE r.status = 'pending' AND r.requester_id <> ? AND s.level = ?`
	args := []any{who.ID, level}
	switch level {
	case LevelTeam:
		if who.TeamID == "" {
			return nil, nil
		}
		where += ` AND s.scope_kind = 'team' AND s.scope_id = ?`
		args = append(args, who.TeamID)
	case LevelDepartment:
		if who.DepartmentID == "" {
			return nil, nil
		}
		where += ` AND s.scope_kind = 'department' AND s.scope_id = ?`
		args = append(args, who.DepartmentID)
	default:
		where += ` AND s.scope_kind = 'enterprise'`
	}
	return e.list(ctx, where, args, limit)
}

// ListDecidedBy 返回这个人决定过某一步的申请（审批历史）。
func (e *Engine) ListDecidedBy(ctx context.Context, who Actor, limit int) ([]*Request, error) {
	return e.list(ctx, ` WHERE r.id IN (SELECT request_id FROM approval_steps WHERE decided_by = ?)`, []any{who.ID}, limit)
}

// PendingCount 返回某人审批中的申请数。
func (e *Engine) PendingCount(ctx context.Context, requesterID string) (int, error) {
	var n int
	err := e.st.R.QueryRowContext(ctx, `SELECT count(*) FROM approval_requests WHERE requester_id = ? AND status = 'pending'`, requesterID).Scan(&n)
	return n, err
}

// Age 返回申请已经等待的时长（看板展示用）。
func (r *Request) Age(now time.Time) time.Duration { return now.Sub(r.CreatedAt) }
