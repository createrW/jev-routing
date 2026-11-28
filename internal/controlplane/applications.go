package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"jevrouting/internal/robot"
	"jevrouting/internal/store"
)

const (
	maxReasonChars  = 2000
	maxModelsPerApp = 20
	maxCommentChars = 2000
)

// me 返回当前人员、所属部门与团队的名字、企业时区，以及能力集合（控制台据此生成导航，KTD3）。
func (s *Server) me(w http.ResponseWriter, r *http.Request, p store.Principal) {
	deptName, teamName := "", ""
	if p.DepartmentID != "" {
		if err := s.d.Store.R.QueryRowContext(r.Context(), `SELECT name FROM departments WHERE id = ?`, p.DepartmentID).Scan(&deptName); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	if p.TeamID != "" {
		if err := s.d.Store.R.QueryRowContext(r.Context(), `SELECT name FROM teams WHERE id = ?`, p.TeamID).Scan(&teamName); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": p.ID, "name": p.Name, "role": p.Role,
		"department_id": p.DepartmentID, "department_name": deptName, "team_id": p.TeamID, "team_name": teamName,
		"ai_user": isAIUser(p), "ai_suspended": p.AISuspended, "timezone": s.location().String(),
		"capabilities": capabilities(p),
	})
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
	type modelView struct {
		ID                    string          `json:"id"`
		Tier                  string          `json:"tier"`
		InputMicroUSDPerMTok  int64           `json:"input_micro_usd_per_mtok"`
		OutputMicroUSDPerMTok int64           `json:"output_micro_usd_per_mtok"`
		ContextWindow         int             `json:"context_window"`
		MaxOutputTokens       int             `json:"max_output_tokens"`
		Supports              map[string]bool `json:"supports"`
	}
	var out []modelView
	for _, m := range s.d.Registry.Models() {
		out = append(out, modelView{ID: m.ID, Tier: string(m.Tier), InputMicroUSDPerMTok: m.Price.InputMicroUSDPerMTok,
			OutputMicroUSDPerMTok: m.Price.OutputMicroUSDPerMTok, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens,
			Supports: map[string]bool{"stream": m.Supports.Stream, "tools": m.Supports.Tools, "vision": m.Supports.Vision, "json": m.Supports.JSON}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

type applicationView struct {
	ID               string        `json:"id"`
	ApplicantID      string        `json:"applicant_id"`
	DepartmentID     string        `json:"department_id"`
	Models           []string      `json:"models"`
	BudgetMicros     int64         `json:"budget_micros"`
	ValiditySeconds  int64         `json:"validity_seconds"`
	BudgetPolicy     string        `json:"budget_policy"`
	Reason           string        `json:"reason"`
	Status           string        `json:"status"`
	StrategyOverride bool          `json:"allow_strategy_override"`
	CreatedAt        string        `json:"created_at"`
	UpdatedAt        string        `json:"updated_at"`
	Decision         *decisionView `json:"decision"`
	GrantID          *string       `json:"grant_id"`
}

type decisionView struct {
	ApproverID string  `json:"approver_id"`
	Decision   string  `json:"decision"`
	Comment    *string `json:"comment"`
	DecidedAt  string  `json:"decided_at"`
}

const applicationSelect = `SELECT a.id, a.applicant_id, a.department_id, a.models_json, a.budget_micros, a.validity_seconds, a.budget_policy,
	a.reason, a.status, a.allow_strategy_override, a.created_at, a.updated_at, d.approver_id, d.decision, d.comment, d.decided_at, g.id
	FROM applications a LEFT JOIN approvals d ON d.application_id = a.id LEFT JOIN grants g ON g.application_id = a.id`

type rowScanner interface{ Scan(...any) error }

func scanApplication(row rowScanner) (applicationView, error) {
	var v applicationView
	var modelsJSON string
	var created, updated int64
	var approver, decision, comment sql.NullString
	var decided sql.NullInt64
	var grantID sql.NullString
	var override int
	if err := row.Scan(&v.ID, &v.ApplicantID, &v.DepartmentID, &modelsJSON, &v.BudgetMicros, &v.ValiditySeconds, &v.BudgetPolicy,
		&v.Reason, &v.Status, &override, &created, &updated, &approver, &decision, &comment, &decided, &grantID); err != nil {
		return v, err
	}
	if err := json.Unmarshal([]byte(modelsJSON), &v.Models); err != nil {
		return v, err
	}
	v.CreatedAt, v.UpdatedAt, v.StrategyOverride = ts(created), ts(updated), override == 1
	if approver.Valid {
		v.Decision = &decisionView{ApproverID: approver.String, Decision: decision.String, DecidedAt: ts(decided.Int64)}
		if comment.Valid {
			v.Decision.Comment = &comment.String
		}
	}
	if grantID.Valid {
		v.GrantID = &grantID.String
	}
	return v, nil
}

func (s *Server) loadApplication(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (applicationView, error) {
	v, err := scanApplication(q.QueryRowContext(ctx, applicationSelect+` WHERE a.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return v, store.ErrNotFound
	}
	return v, err
}

type createApplicationReq struct {
	Models          []string `json:"models"`
	BudgetMicros    int64    `json:"budget_micros"`
	ValiditySeconds int64    `json:"validity_seconds"`
	BudgetPolicy    string   `json:"budget_policy"`
	Reason          string   `json:"reason"`
	// StrategyOverride 申请评测 grant：允许用 x-jev-strategy 覆盖路由策略，只在 dev 模式下可用。
	StrategyOverride bool `json:"allow_strategy_override"`
}

func (s *Server) validateApplication(req *createApplicationReq) error {
	if len(req.Models) == 0 || len(req.Models) > maxModelsPerApp {
		return errf(http.StatusBadRequest, "invalid_request", "models must list between 1 and %d model ids", maxModelsPerApp)
	}
	seen := map[string]bool{}
	for _, id := range req.Models {
		if seen[id] {
			return errf(http.StatusBadRequest, "invalid_request", "model %q is listed twice", id)
		}
		seen[id] = true
		if _, ok := s.d.Registry.Get(id); !ok {
			return errf(http.StatusBadRequest, "invalid_request", "unknown or disabled model %q", id)
		}
	}
	if req.BudgetMicros <= 0 || req.BudgetMicros > s.d.Policy.MaxGrantBudgetMicroUSD {
		return errf(http.StatusBadRequest, "invalid_request", "budget_micros must be between 1 and %d", s.d.Policy.MaxGrantBudgetMicroUSD)
	}
	maxValidity := int64(s.d.Policy.MaxGrantValidity.D() / time.Second)
	if req.ValiditySeconds <= 0 || req.ValiditySeconds > maxValidity {
		return errf(http.StatusBadRequest, "invalid_request", "validity_seconds must be between 1 and %d", maxValidity)
	}
	if req.BudgetPolicy == "" {
		req.BudgetPolicy = s.d.Policy.DefaultBudgetPolicy
	}
	if req.BudgetPolicy != "downgrade" && req.BudgetPolicy != "reject" {
		return errf(http.StatusBadRequest, "invalid_request", "budget_policy must be downgrade or reject")
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n == 0 || n > maxReasonChars {
		return errf(http.StatusBadRequest, "invalid_request", "reason must be between 1 and %d characters", maxReasonChars)
	}
	if req.StrategyOverride && !s.d.DevMode {
		return errf(http.StatusBadRequest, "invalid_request", "allow_strategy_override is only available in dev mode (evaluation grants)")
	}
	return nil
}

func (s *Server) createApplication(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !isAIUser(p) {
		s.fail(w, r, errNotAIUser)
		return
	}
	var req createApplicationReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.validateApplication(&req); err != nil {
		s.fail(w, r, err)
		return
	}
	id := store.NewID()
	modelsJSON, _ := json.Marshal(req.Models)
	var view applicationView
	err := s.d.Store.WriteTx(r.Context(), func(tx *sql.Tx) error {
		now := s.d.Now()
		ms := store.Millis(now)
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO applications (id, applicant_id, department_id, models_json, budget_micros,
			validity_seconds, budget_policy, reason, status, allow_strategy_override, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
			id, p.ID, p.DepartmentID, string(modelsJSON), req.BudgetMicros, req.ValiditySeconds, req.BudgetPolicy, req.Reason, boolInt(req.StrategyOverride), ms, ms); err != nil {
			return err
		}
		if err := store.InsertAudit(r.Context(), tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: p.ID,
			Action: "application.create", ObjectType: "application", ObjectID: id, AfterState: "pending"}); err != nil {
			return err
		}
		var err error
		view, err = s.loadApplication(r.Context(), tx, id)
		return err
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) listApplications(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var wh where
	if !requestScopeOf(p).apply(&wh, "a.applicant_id", "", "a.department_id") {
		s.fail(w, r, errNoScope)
		return
	}
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if st := r.URL.Query().Get("status"); st != "" {
		wh.add("a.status = ?", st)
	}
	if pg.Cursor != "" {
		wh.add("a.id < ?", pg.Cursor)
	}
	rows, err := s.d.Store.R.QueryContext(r.Context(), applicationSelect+wh.sql()+` ORDER BY a.id DESC LIMIT ?`, append(wh.args, pg.Limit+1)...)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer rows.Close()
	items := []applicationView{}
	for rows.Next() {
		v, err := scanApplication(rows)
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
	writeJSON(w, http.StatusOK, paged(items, pg.Limit, func(v applicationView) string { return v.ID }))
}

// paged 截断到 limit 并给出下一页游标。
func paged[T any](items []T, limit int, id func(T) string) map[string]any {
	out := map[string]any{"items": items, "next_cursor": nil}
	if len(items) > limit {
		out["items"] = items[:limit]
		out["next_cursor"] = id(items[limit-1])
	}
	return out
}

func (s *Server) getApplication(w http.ResponseWriter, r *http.Request, p store.Principal) {
	v, err := s.loadApplication(r.Context(), s.d.Store.R, r.PathValue("id"))
	if err == nil && !s.ownerVisible(r.Context(), requestScopeOf(p), v.ApplicantID, v.DepartmentID) {
		err = store.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// decisionTarget 在审批事务中加载申请并校验审批人：非 manager 在查找之前就返回 403（不泄露是否存在），
// 跨部门或不存在为 404，审批自己的申请为 403。
func (s *Server) decisionTarget(ctx context.Context, tx *sql.Tx, p store.Principal, id string) (applicationView, error) {
	app, err := s.loadApplication(ctx, tx, id)
	if err != nil {
		return app, err
	}
	if app.DepartmentID != p.DepartmentID {
		return app, store.ErrNotFound
	}
	if app.ApplicantID == p.ID {
		return app, errf(http.StatusForbidden, "forbidden", "you cannot decide your own application")
	}
	return app, nil
}

type approveReq struct {
	Comment string `json:"comment"`
}

func (s *Server) approveApplication(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var req approveReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	req.Comment = strings.TrimSpace(req.Comment)
	if utf8.RuneCountInString(req.Comment) > maxCommentChars {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "comment must be at most %d characters", maxCommentChars))
		return
	}
	id := r.PathValue("id")
	var grantID string
	newlyApproved := false
	err := s.d.Store.WriteTx(r.Context(), func(tx *sql.Tx) error {
		app, err := s.decisionTarget(r.Context(), tx, p, id)
		if err != nil {
			return err
		}
		switch app.Status {
		case "approved":
			// 重复批准（包括并发的第二次）没有额外效果，返回同一个 grant（AE4）。
			if app.GrantID == nil {
				return errf(http.StatusConflict, "conflict", "application is approved but has no grant")
			}
			grantID = *app.GrantID
			return nil
		case "pending":
		default:
			return errf(http.StatusConflict, "conflict", "application is %s and can no longer be approved", app.Status)
		}
		var active int
		if err := tx.QueryRowContext(r.Context(), `SELECT active FROM principals WHERE id = ?`, app.ApplicantID).Scan(&active); err != nil {
			return err
		}
		if active != 1 {
			return errf(http.StatusConflict, "conflict", "the applicant is no longer an active principal")
		}
		now := s.d.Now()
		ms := store.Millis(now)
		res, err := tx.ExecContext(r.Context(), `UPDATE applications SET status = 'approved', updated_at = ? WHERE id = ? AND status = 'pending'`, ms, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errf(http.StatusConflict, "conflict", "application changed concurrently, retry")
		}
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO approvals (id, application_id, approver_id, decision, comment, decided_at)
			VALUES (?, ?, ?, 'approved', ?, ?)`, store.NewID(), id, p.ID, nullable(req.Comment), ms); err != nil {
			return err
		}
		grantID = store.NewID()
		limit := app.BudgetMicros
		if err := robot.EnqueueIssue(r.Context(), tx, robot.NewGrant{ID: grantID, Kind: robot.KindApplied, ApplicationID: id, PrincipalID: app.ApplicantID,
			DepartmentID: app.DepartmentID, Models: app.Models, BudgetPolicy: app.BudgetPolicy, AllowStrategyOverride: app.StrategyOverride,
			ExpiresAt: now.Add(time.Duration(app.ValiditySeconds) * time.Second), LimitMicros: &limit}, now); err != nil {
			return err
		}
		newlyApproved = true
		return store.InsertAudit(r.Context(), tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: p.ID,
			Action: "application.approve", ObjectType: "application", ObjectID: id, BeforeState: "pending", AfterState: "approved",
			Details: map[string]any{"grant_id": grantID}})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if newlyApproved {
		// 同步尝试签发一次；失败时 grant 停留在 issuing，由机器人后台按退避重试。
		if err := s.d.Robot.IssueNow(r.Context(), grantID); err != nil {
			s.warn("synchronous issue for grant %s failed, the robot will retry: %v", grantID, err)
		}
	}
	app, err := s.loadApplication(r.Context(), s.d.Store.R, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	g, err := s.loadGrant(r.Context(), grantID, p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"application": app, "grant": g})
}

type rejectReq struct {
	Reason string `json:"reason"`
}

func (s *Server) rejectApplication(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var req rejectReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n == 0 || n > maxCommentChars {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "reason is required (at most %d characters)", maxCommentChars))
		return
	}
	id := r.PathValue("id")
	err := s.d.Store.WriteTx(r.Context(), func(tx *sql.Tx) error {
		app, err := s.decisionTarget(r.Context(), tx, p, id)
		if err != nil {
			return err
		}
		switch app.Status {
		case "rejected":
			return nil
		case "pending":
		default:
			return errf(http.StatusConflict, "conflict", "application is %s and can no longer be rejected", app.Status)
		}
		now := s.d.Now()
		ms := store.Millis(now)
		res, err := tx.ExecContext(r.Context(), `UPDATE applications SET status = 'rejected', updated_at = ? WHERE id = ? AND status = 'pending'`, ms, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errf(http.StatusConflict, "conflict", "application changed concurrently, retry")
		}
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO approvals (id, application_id, approver_id, decision, comment, decided_at)
			VALUES (?, ?, ?, 'rejected', ?, ?)`, store.NewID(), id, p.ID, req.Reason, ms); err != nil {
			return err
		}
		return store.InsertAudit(r.Context(), tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: p.ID,
			Action: "application.reject", ObjectType: "application", ObjectID: id, BeforeState: "pending", AfterState: "rejected",
			Reason: req.Reason})
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	app, err := s.loadApplication(r.Context(), s.d.Store.R, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"application": app})
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
