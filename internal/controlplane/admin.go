package controlplane

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"jevrouting/internal/ledger"
	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

// adminPrincipal 是 Key 分配总览里的一个人员。
type adminPrincipal struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Role            string           `json:"role"`
	DepartmentID    string           `json:"department_id"`
	TeamID          string           `json:"team_id"`
	Active          bool             `json:"active"`
	AIUser          bool             `json:"ai_user"`
	AISuspended     bool             `json:"ai_suspended"`
	SuspendedAt     *string          `json:"suspended_at,omitempty"`
	SuspendedBy     *string          `json:"suspended_by,omitempty"`
	SuspendedReason *string          `json:"suspended_reason,omitempty"`
	QuotaToday      *ledger.DayUsage `json:"quota_today,omitempty"`
	Keys            []keyView        `json:"keys"`
}

// adminTask 是签发中或失败的机器人任务。
type adminTask struct {
	ID            string  `json:"id"`
	Kind          string  `json:"kind"`
	GrantID       string  `json:"grant_id"`
	PrincipalID   string  `json:"principal_id"`
	Attempts      int     `json:"attempts"`
	LastError     *string `json:"last_error"`
	NextAttemptAt string  `json:"next_attempt_at"`
}

// adminKeys 是企业 AI 管理员的 Key 分配总览（R18）：全部人员、他们的 Key（默认或申请所得）与状态、今天的额度使用、
// 停用状态，以及签发中与失败的机器人任务。
func (s *Server) adminKeys(w http.ResponseWriter, r *http.Request, _ store.Principal) {
	ctx := r.Context()
	people, err := s.d.Store.ListPrincipals(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	byID := map[string]*adminPrincipal{}
	items := make([]*adminPrincipal, 0, len(people))
	for _, p := range people {
		ap := &adminPrincipal{ID: p.ID, Name: p.Name, Role: p.Role, DepartmentID: p.DepartmentID, TeamID: p.TeamID, Active: p.Active,
			AIUser: p.IsAIUser(), AISuspended: p.AISuspended, Keys: []keyView{}}
		byID[p.ID] = ap
		items = append(items, ap)
	}
	// 停用信息。
	rows, err := s.d.Store.R.QueryContext(ctx, `SELECT id, suspended_at, suspended_by, suspended_reason FROM principals WHERE ai_suspended = 1`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for rows.Next() {
		var id string
		var at sql.NullInt64
		var by, reason sql.NullString
		if err := rows.Scan(&id, &at, &by, &reason); err != nil {
			rows.Close()
			s.fail(w, r, err)
			return
		}
		if ap := byID[id]; ap != nil {
			if at.Valid {
				ap.SuspendedAt = tsPtr(&at.Int64)
			}
			ap.SuspendedBy, ap.SuspendedReason = nstr(by), nstr(reason)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.fail(w, r, err)
		return
	}
	rows.Close()
	// Key：存活的全部，加上最近 30 天内结束的（撤销、过期），避免历史无限增长。
	since := store.Millis(s.d.Now().AddDate(0, 0, -30))
	krows, err := s.d.Store.R.QueryContext(ctx, keySelect+` WHERE kind <> 'byok' AND (status IN ('issuing', 'active') OR updated_at >= ?) ORDER BY created_at DESC, id DESC`, since)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	summary := map[string]int{}
	for krows.Next() {
		k, err := s.scanKey(krows)
		if err != nil {
			krows.Close()
			s.fail(w, r, err)
			return
		}
		summary["keys_"+k.EffectiveStatus]++
		if ap := byID[k.PrincipalID]; ap != nil {
			ap.Keys = append(ap.Keys, k)
		}
	}
	if err := krows.Err(); err != nil {
		krows.Close()
		s.fail(w, r, err)
		return
	}
	krows.Close()
	// 今天的额度使用（没有额度账户的人今天还没有用过）。
	today := s.d.Ledger.Today()
	qrows, err := s.d.Store.R.QueryContext(ctx, `SELECT principal_id, limit_micros, settled_micros, held_micros FROM budget_accounts
		WHERE owner_kind = 'quota' AND quota_day = ?`, today)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for qrows.Next() {
		var pid string
		u := ledger.DayUsage{Day: today}
		if err := qrows.Scan(&pid, &u.LimitMicros, &u.SettledMicros, &u.HeldMicros); err != nil {
			qrows.Close()
			s.fail(w, r, err)
			return
		}
		if ap := byID[pid]; ap != nil {
			ap.QuotaToday = &u
		}
	}
	if err := qrows.Err(); err != nil {
		qrows.Close()
		s.fail(w, r, err)
		return
	}
	qrows.Close()
	base := s.d.Ledger.Quota().DailyBaseMicros
	for _, ap := range items {
		if ap.QuotaToday == nil && ap.AIUser {
			ap.QuotaToday = &ledger.DayUsage{Day: today, LimitMicros: base}
		}
		switch {
		case ap.AISuspended:
			summary["suspended"]++
		case ap.AIUser:
			summary["ai_users"]++
		}
	}
	// 签发中与失败的任务。
	trows, err := s.d.Store.R.QueryContext(ctx, `SELECT o.id, o.kind, o.grant_id, g.principal_id, o.attempts, o.last_error, o.next_attempt_at
		FROM outbox o JOIN grants g ON g.id = o.grant_id WHERE o.status = 'pending' ORDER BY o.created_at LIMIT 200`)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	tasks := []adminTask{}
	for trows.Next() {
		var t adminTask
		var lastErr sql.NullString
		var next int64
		if err := trows.Scan(&t.ID, &t.Kind, &t.GrantID, &t.PrincipalID, &t.Attempts, &lastErr, &next); err != nil {
			trows.Close()
			s.fail(w, r, err)
			return
		}
		t.LastError, t.NextAttemptAt = nstr(lastErr), ts(next)
		if t.Attempts > 0 {
			summary["failing_tasks"]++
		}
		tasks = append(tasks, t)
	}
	if err := trows.Err(); err != nil {
		trows.Close()
		s.fail(w, r, err)
		return
	}
	trows.Close()
	summary["principals"] = len(items)
	summary["pending_tasks"] = len(tasks)
	writeJSON(w, http.StatusOK, map[string]any{"quota_day": today, "items": items, "tasks": tasks, "summary": summary})
}

type reasonReq struct {
	Reason string `json:"reason"`
}

func readReason(r *http.Request) (string, error) {
	var req reasonReq
	if err := decode(r, &req); err != nil {
		return "", err
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n == 0 || n > maxCommentChars {
		return "", errf(http.StatusBadRequest, "invalid_request", "reason is required (at most %d characters)", maxCommentChars)
	}
	return req.Reason, nil
}

// suspendPrincipal 停用一个人的 AI 使用权（R18、AE7）：撤销他名下全部 Key 且不自动换发；VK 停用先同步尝试一次。
func (s *Server) suspendPrincipal(w http.ResponseWriter, r *http.Request, p store.Principal) {
	reason, err := readReason(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id := r.PathValue("id")
	res, err := s.d.Robot.Suspend(r.Context(), id, robot.Actor{Kind: store.ActorPrincipal, ID: p.ID}, reason)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, gid := range res.Revoked {
		if err := s.d.Robot.RevokeNow(r.Context(), gid); err != nil {
			s.warn("synchronous VK deactivation for grant %s failed, the robot will retry: %v", gid, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"principal_id": id, "changed": res.Changed, "revoked": nonNil(res.Revoked)})
}

// reprovisionPrincipal 解除停用并立即签发默认 Key（R18、AE7）。
func (s *Server) reprovisionPrincipal(w http.ResponseWriter, r *http.Request, p store.Principal) {
	reason, err := readReason(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id := r.PathValue("id")
	issued, err := s.d.Robot.Reprovision(r.Context(), id, robot.Actor{Kind: store.ActorPrincipal, ID: p.ID}, reason)
	switch {
	case errors.Is(err, robot.ErrNotAIUser):
		s.fail(w, r, errf(http.StatusConflict, "not_ai_user", "only active members of a department can have AI keys"))
		return
	case err != nil:
		s.fail(w, r, err)
		return
	}
	for _, gid := range issued {
		if err := s.d.Robot.IssueNow(r.Context(), gid); err != nil {
			s.warn("synchronous issue of grant %s failed, the robot will retry: %v", gid, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"principal_id": id, "issued": nonNil(issued)})
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}
