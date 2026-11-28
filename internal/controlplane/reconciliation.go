package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"jevrouting/internal/ledger"
	"jevrouting/internal/reconcile"
	"jevrouting/internal/store"
)

type reconItemView struct {
	ID            string          `json:"id"`
	ReservationID *string         `json:"reservation_id"`
	AttemptNo     *int64          `json:"attempt_no"`
	Kind          string          `json:"kind"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	Resolution    *string         `json:"resolution"`
	Details       json.RawMessage `json:"details"`
	CreatedAt     string          `json:"created_at"`
	ResolvedAt    *string         `json:"resolved_at"`
	ResolvedBy    *string         `json:"resolved_by"`
	GrantID       *string         `json:"grant_id"`
	DepartmentID  *string         `json:"department_id"`
	State         *string         `json:"reservation_state"`
	SettledMicros *int64          `json:"settled_micros"`
	ReserveMicros *int64          `json:"reserve_micros"`
}

// listReconciliation 列出对账项（ops / admin）：可按 status、kind、reservation_id 过滤，游标为 id。
func (s *Server) listReconciliation(w http.ResponseWriter, r *http.Request, p store.Principal) {
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var wh where
	q := r.URL.Query()
	for param, col := range map[string]string{"status": "i.status", "kind": "i.kind", "reservation_id": "i.reservation_id"} {
		if v := q.Get(param); v != "" {
			wh.add(col+" = ?", v)
		}
	}
	if pg.Cursor != "" {
		wh.add("i.id < ?", pg.Cursor)
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), `SELECT i.id, i.reservation_id, i.attempt_no, i.kind, i.reason, i.status, i.resolution,
		i.details_json, i.created_at, i.resolved_at, i.resolved_by_kind, i.resolved_by_id, rv.grant_id, rv.department_id, rv.state,
		rv.settled_micros, rv.reserve_micros
		FROM reconciliation_items i LEFT JOIN reservations rv ON rv.id = i.reservation_id`+wh.sql()+` ORDER BY i.id DESC LIMIT ?`,
		append(wh.args, pg.Limit+1)...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []reconItemView{}
	for rows.Next() {
		var v reconItemView
		var resID, resolution, details, byKind, byID, grant, dept, state sql.NullString
		var attempt, resolvedAt, settled, reserve sql.NullInt64
		var created int64
		if err := rows.Scan(&v.ID, &resID, &attempt, &v.Kind, &v.Reason, &v.Status, &resolution, &details, &created, &resolvedAt,
			&byKind, &byID, &grant, &dept, &state, &settled, &reserve); err != nil {
			s.fail(w, r, err)
			return
		}
		v.ReservationID, v.AttemptNo, v.Resolution, v.Details = nstr(resID), nint(attempt), nstr(resolution), rawJSON(details)
		v.CreatedAt = ts(created)
		if resolvedAt.Valid {
			v.ResolvedAt = tsPtr(&resolvedAt.Int64)
		}
		if byKind.Valid {
			by := byKind.String + ":" + byID.String
			v.ResolvedBy = &by
		}
		v.GrantID, v.DepartmentID, v.State, v.SettledMicros, v.ReserveMicros = nstr(grant), nstr(dept), nstr(state), nint(settled), nint(reserve)
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, paged(items, pg.Limit, func(v reconItemView) string { return v.ID }))
}

func (s *Server) runReconciliation(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if s.d.Reconciler == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "unavailable", "the reconciler is not running"))
		return
	}
	// 已有一轮在运行时立即返回“正在运行”，不排队阻塞控制面请求（KTD15）。
	rep, err := s.d.Reconciler.TryRunOnce(r.Context())
	if errors.Is(err, reconcile.ErrRunning) {
		w.Header().Set("Retry-After", "5")
		s.fail(w, r, errf(http.StatusConflict, "reconcile_running", "a reconciliation run is already in progress; retry shortly"))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": rep})
}

type itemActionReq struct {
	Reason       string `json:"reason"`
	AmountMicros int64  `json:"amount_micros"`
}

func (s *Server) acceptItem(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.itemAction(w, r, p, false)
}

func (s *Server) adjustItem(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.itemAction(w, r, p, true)
}

// itemAction 接受或调整一个对账项：调整写一条带 actor、reason 与对账项 id 的 adjust 分录，申请人不能调整自己的费用（KTD22）。
func (s *Server) itemAction(w http.ResponseWriter, r *http.Request, p store.Principal, adjust bool) {
	var req itemActionReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n == 0 || n > maxCommentChars {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "reason is required (at most %d characters)", maxCommentChars))
		return
	}
	if adjust && req.AmountMicros == 0 {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "amount_micros must be a non-zero signed amount"))
		return
	}
	if req.AmountMicros > ledger.MaxAdjustMicros || req.AmountMicros < -ledger.MaxAdjustMicros {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "amount_micros must be within ±%d", ledger.MaxAdjustMicros))
		return
	}
	if !adjust && req.AmountMicros != 0 {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "accept does not take amount_micros; use adjust"))
		return
	}
	id := r.PathValue("id")
	action := "reconciliation.accept"
	if adjust {
		action = "reconciliation.adjust"
	}
	// 审计与账本调整同事务提交，避免调整已生效而审计丢失。
	state, err := s.d.Ledger.ResolveItem(r.Context(), ledger.ItemAction{ItemID: id, ActorKind: store.ActorPrincipal, ActorID: p.ID,
		Reason: req.Reason, AdjustMicros: req.AmountMicros,
		Audit: func(ctx context.Context, tx *sql.Tx, state string) error {
			return store.InsertAudit(ctx, tx, s.d.Now(), store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: p.ID, Action: action,
				ObjectType: "reconciliation_item", ObjectID: id, AfterState: "resolved", Reason: req.Reason,
				Details: map[string]any{"amount_micros": req.AmountMicros, "reservation_state": state}})
		}})
	switch {
	case err == nil:
	case errors.Is(err, ledger.ErrItemNotFound):
		s.fail(w, r, errNotFound)
		return
	case errors.Is(err, ledger.ErrItemNotOpen):
		s.fail(w, r, errf(http.StatusConflict, "conflict", "the reconciliation item is already resolved"))
		return
	case errors.Is(err, ledger.ErrSelfAdjustment):
		s.fail(w, r, errf(http.StatusForbidden, "forbidden", "the grant's applicant cannot adjust their own charges"))
		return
	case errors.Is(err, ledger.ErrAdjustmentInvalid):
		s.fail(w, r, errf(http.StatusConflict, "conflict", "%v", err))
		return
	default:
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item_id": id, "reservation_state": state})
}

type auditView struct {
	ID           int64           `json:"id"`
	At           string          `json:"at"`
	Actor        string          `json:"actor"`
	Action       string          `json:"action"`
	ObjectType   string          `json:"object_type"`
	ObjectID     string          `json:"object_id"`
	Result       string          `json:"result"`
	BeforeState  *string         `json:"before_state"`
	AfterState   *string         `json:"after_state"`
	Reason       *string         `json:"reason"`
	JevRequestID *string         `json:"jev_request_id"`
	Details      json.RawMessage `json:"details"`
}

// listAudit 只读查询审计日志（ops / admin）：可按 object_type、object_id、action、actor_id 过滤，游标为自增 id。
func (s *Server) listAudit(w http.ResponseWriter, r *http.Request, p store.Principal) {
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var wh where
	q := r.URL.Query()
	for param, col := range map[string]string{"object_type": "object_type", "object_id": "object_id", "action": "action", "actor_id": "actor_id"} {
		if v := q.Get(param); v != "" {
			wh.add(col+" = ?", v)
		}
	}
	if pg.Cursor != "" {
		c, err := strconv.ParseInt(pg.Cursor, 10, 64)
		if err != nil {
			s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "invalid cursor"))
			return
		}
		wh.add("id < ?", c)
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), `SELECT id, at, actor_kind, actor_id, action, object_type, object_id, result, before_state,
		after_state, reason, jev_request_id, details_json FROM audit_log`+wh.sql()+` ORDER BY id DESC LIMIT ?`, append(wh.args, pg.Limit+1)...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []auditView{}
	for rows.Next() {
		var v auditView
		var at int64
		var kind, actor string
		var before, after, reason, reqID, details sql.NullString
		if err := rows.Scan(&v.ID, &at, &kind, &actor, &v.Action, &v.ObjectType, &v.ObjectID, &v.Result, &before, &after, &reason, &reqID, &details); err != nil {
			s.fail(w, r, err)
			return
		}
		v.At, v.Actor = ts(at), kind+":"+actor
		v.BeforeState, v.AfterState, v.Reason, v.JevRequestID, v.Details = nstr(before), nstr(after), nstr(reason), nstr(reqID), rawJSON(details)
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, paged(items, pg.Limit, func(v auditView) string { return strconv.FormatInt(v.ID, 10) }))
}
