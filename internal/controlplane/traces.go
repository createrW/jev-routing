package controlplane

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"jevrouting/internal/store"
)

// traceView 是请求追踪的元数据（库中不保存 prompt 或输出内容）。
type traceView struct {
	JevRequestID    string          `json:"jev_request_id"`
	GrantID         *string         `json:"grant_id"`
	PrincipalID     *string         `json:"principal_id"`
	DepartmentID    *string         `json:"department_id"`
	ReceivedAt      string          `json:"received_at"`
	Endpoint        string          `json:"endpoint"`
	Stream          bool            `json:"stream"`
	RequestedModel  *string         `json:"requested_model"`
	Strategy        *string         `json:"strategy"`
	RouteSource     *string         `json:"route_source"`
	RouteReason     *string         `json:"route_reason"`
	DesiredTier     *string         `json:"desired_tier"`
	TargetModel     *string         `json:"target_model"`
	Fallbacks       json.RawMessage `json:"fallbacks"`
	Decision        string          `json:"decision"`
	RejectStatus    *int64          `json:"reject_status"`
	RejectCode      *string         `json:"reject_code"`
	ServedModel     *string         `json:"served_model"`
	AttemptsCount   *int64          `json:"attempts_count"`
	LatencyMS       *int64          `json:"latency_ms"`
	TTFTMS          *int64          `json:"ttft_ms"`
	CostMicros      *int64          `json:"cost_micros"`
	SettlementState *string         `json:"settlement_state"`
	CompletedAt     *string         `json:"completed_at"`
}

const traceSelect = `SELECT jev_request_id, grant_id, principal_id, department_id, received_at, endpoint, stream, requested_model, strategy,
	route_source, route_reason, desired_tier, target_model, fallbacks_json, decision, reject_status, reject_code, served_model,
	attempts_count, latency_ms, ttft_ms, cost_micros, settlement_state, completed_at FROM request_traces`

func nstr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func nint(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func rawJSON(v sql.NullString) json.RawMessage {
	if !v.Valid || v.String == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(v.String)
}

func scanTrace(row rowScanner) (traceView, error) {
	var v traceView
	var grant, principal, dept, reqModel, strategy, src, reason, tier, target, fallbacks, rejCode, served, settle sql.NullString
	var rejStatus, attempts, latency, ttft, cost, completed sql.NullInt64
	var received int64
	var stream int
	if err := row.Scan(&v.JevRequestID, &grant, &principal, &dept, &received, &v.Endpoint, &stream, &reqModel, &strategy,
		&src, &reason, &tier, &target, &fallbacks, &v.Decision, &rejStatus, &rejCode, &served,
		&attempts, &latency, &ttft, &cost, &settle, &completed); err != nil {
		return v, err
	}
	v.GrantID, v.PrincipalID, v.DepartmentID = nstr(grant), nstr(principal), nstr(dept)
	v.ReceivedAt, v.Stream = ts(received), stream == 1
	v.RequestedModel, v.Strategy, v.RouteSource, v.RouteReason = nstr(reqModel), nstr(strategy), nstr(src), nstr(reason)
	v.DesiredTier, v.TargetModel, v.Fallbacks = nstr(tier), nstr(target), rawJSON(fallbacks)
	v.RejectStatus, v.RejectCode, v.ServedModel = nint(rejStatus), nstr(rejCode), nstr(served)
	v.AttemptsCount, v.LatencyMS, v.TTFTMS, v.CostMicros = nint(attempts), nint(latency), nint(ttft), nint(cost)
	v.SettlementState = nstr(settle)
	if completed.Valid {
		v.CompletedAt = tsPtr(&completed.Int64)
	}
	return v, nil
}

func (s *Server) listRequests(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var wh where
	if !scope(p, &wh, "principal_id", "department_id") {
		s.fail(w, r, errForbidden)
		return
	}
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	q := r.URL.Query()
	for param, col := range map[string]string{"grant_id": "grant_id", "request_id": "jev_request_id", "decision": "decision",
		"settlement_state": "settlement_state", "served_model": "served_model"} {
		if v := q.Get(param); v != "" {
			wh.add(col+" = ?", v)
		}
	}
	for param, op := range map[string]string{"from": ">=", "to": "<"} {
		if v := q.Get(param); v != "" {
			t, err := parseTime(param, v)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			wh.add("received_at "+op+" ?", store.Millis(t))
		}
	}
	if pg.Cursor != "" {
		wh.add("jev_request_id < ?", pg.Cursor)
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), traceSelect+wh.sql()+` ORDER BY jev_request_id DESC LIMIT ?`, append(wh.args, pg.Limit+1)...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []traceView{}
	for rows.Next() {
		v, err := scanTrace(rows)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, paged(items, pg.Limit, func(v traceView) string { return v.JevRequestID }))
}

type attemptView struct {
	AttemptNo                int64   `json:"attempt_no"`
	Model                    string  `json:"model"`
	DispatchedAt             string  `json:"dispatched_at"`
	CompletedAt              *string `json:"completed_at"`
	UsageState               string  `json:"usage_state"`
	Outcome                  *string `json:"outcome"`
	StatusCode               *int64  `json:"status_code"`
	ErrorCode                *string `json:"error_code"`
	PromptTokens             *int64  `json:"prompt_tokens"`
	CompletionTokens         *int64  `json:"completion_tokens"`
	CostMicros               *int64  `json:"cost_micros"`
	UsageEstimated           bool    `json:"usage_estimated"`
	DeliveredOutputTokensEst *int64  `json:"delivered_output_tokens_est"`
	FirstContentAt           *string `json:"first_content_at"`
	BifrostLogID             *string `json:"bifrost_log_id,omitempty"`  // 仅 ops / admin
	BifrostLogURL            *string `json:"bifrost_log_url,omitempty"` // 仅 ops / admin；Bifrost admin API，需要 admin 凭证
}

type reservationView struct {
	State                string  `json:"state"`
	ReserveMicros        int64   `json:"reserve_micros"`
	SettledMicros        int64   `json:"settled_micros"`
	PromptTokensEst      int64   `json:"prompt_tokens_est"`
	MaxOutputTokens      int64   `json:"max_output_tokens"`
	TailAllowanceTokens  int64   `json:"tail_allowance_tokens"`
	FinalizedAt          *string `json:"finalized_at"`
	DepartmentAtAdmitted string  `json:"department_at_admission"`
}

func (s *Server) getRequest(w http.ResponseWriter, r *http.Request, p store.Principal) {
	id := r.PathValue("id")
	ctx := r.Context()
	var out map[string]any
	err := s.d.Store.ReadTx(ctx, func(tx *sql.Tx) error {
		v, err := scanTrace(tx.QueryRowContext(ctx, traceSelect+` WHERE jev_request_id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		owner, dept := "", ""
		if v.PrincipalID != nil {
			owner = *v.PrincipalID
		}
		if v.DepartmentID != nil {
			dept = *v.DepartmentID
		}
		if p.Role == roleFinance || !canSee(p, owner, dept) {
			return store.ErrNotFound
		}
		var candidates, jevAnswer sql.NullString
		var contentSent int
		var charsSent, reserve, promptBytes, promptEst, maxOut sql.NullInt64
		var routingCost int64
		if err := tx.QueryRowContext(ctx, `SELECT candidates_json, jev_json, jev_content_sent, jev_chars_sent, routing_cost_micros,
			reserve_micros, prompt_bytes, prompt_tokens_est, max_output_tokens FROM request_traces WHERE jev_request_id = ?`, id).
			Scan(&candidates, &jevAnswer, &contentSent, &charsSent, &routingCost, &reserve, &promptBytes, &promptEst, &maxOut); err != nil {
			return err
		}
		out = map[string]any{
			"trace": v, "candidates": rawJSON(candidates), "jev": rawJSON(jevAnswer),
			"jev_content_sent": contentSent == 1, "jev_chars_sent": nint(charsSent), "routing_cost_micros": routingCost,
			"reserve_micros": nint(reserve), "prompt_bytes": nint(promptBytes), "prompt_tokens_est": nint(promptEst),
			"max_output_tokens": nint(maxOut), "attempts": []attemptView{}, "reservation": nil,
		}
		var res reservationView
		var finalized sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT state, reserve_micros, settled_micros, prompt_tokens_est, max_output_tokens,
			tail_allowance_tokens, finalized_at, department_id FROM reservations WHERE id = ?`, id).
			Scan(&res.State, &res.ReserveMicros, &res.SettledMicros, &res.PromptTokensEst, &res.MaxOutputTokens,
				&res.TailAllowanceTokens, &finalized, &res.DepartmentAtAdmitted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // 被拒绝的请求没有预留
		}
		if err != nil {
			return err
		}
		if finalized.Valid {
			res.FinalizedAt = tsPtr(&finalized.Int64)
		}
		out["reservation"] = res
		rows, err := tx.QueryContext(ctx, `SELECT attempt_no, model, dispatched_at, completed_at, usage_state, outcome, status_code,
			error_code, prompt_tokens, completion_tokens, cost_micros, usage_estimated, delivered_output_tokens_est, first_content_at,
			bifrost_log_id FROM attempts WHERE reservation_id = ? ORDER BY attempt_no`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		attempts := []attemptView{}
		for rows.Next() {
			var a attemptView
			var dispatched int64
			var completedAt, firstContent sql.NullInt64
			var outcome, errCode, logID sql.NullString
			var status, prompt, completion, cost, delivered sql.NullInt64
			var estimated int
			if err := rows.Scan(&a.AttemptNo, &a.Model, &dispatched, &completedAt, &a.UsageState, &outcome, &status,
				&errCode, &prompt, &completion, &cost, &estimated, &delivered, &firstContent, &logID); err != nil {
				return err
			}
			a.DispatchedAt = ts(dispatched)
			if completedAt.Valid {
				a.CompletedAt = tsPtr(&completedAt.Int64)
			}
			if firstContent.Valid {
				a.FirstContentAt = tsPtr(&firstContent.Int64)
			}
			a.Outcome, a.StatusCode, a.ErrorCode = nstr(outcome), nint(status), nstr(errCode)
			a.PromptTokens, a.CompletionTokens, a.CostMicros = nint(prompt), nint(completion), nint(cost)
			a.UsageEstimated, a.DeliveredOutputTokensEst = estimated == 1, nint(delivered)
			if logID.Valid && canSeeBifrostLogs(p) {
				u := "/api/logs/" + url.PathEscape(logID.String)
				a.BifrostLogID, a.BifrostLogURL = &logID.String, &u
			}
			attempts = append(attempts, a)
		}
		out["attempts"] = attempts
		return rows.Err()
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
