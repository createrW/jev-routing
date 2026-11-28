package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"jevrouting/internal/approval"
	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

func actorOf(p store.Principal) approval.Actor {
	return approval.Actor{ID: p.ID, Role: p.Role, DepartmentID: p.DepartmentID, TeamID: p.TeamID}
}

// approvalError 把审批引擎的错误映射为 API 错误。
func approvalError(err error) error {
	switch {
	case errors.Is(err, approval.ErrInvalid):
		return errf(http.StatusBadRequest, "invalid_request", "%s", err.Error())
	case errors.Is(err, approval.ErrQuotaExtraLimit):
		return errf(http.StatusBadRequest, "quota_extra_limit", "%s", err.Error())
	case errors.Is(err, approval.ErrReasonRequired):
		return errf(http.StatusBadRequest, "invalid_request", "a reason is required to reject")
	case errors.Is(err, approval.ErrNoApprover):
		return errf(http.StatusBadRequest, "no_approver", "no approver is available at any level for this request; contact the AI administrator")
	case errors.Is(err, approval.ErrNotAIUser):
		return errNotAIUser
	case errors.Is(err, approval.ErrTooManyPending):
		return errf(http.StatusTooManyRequests, "too_many_pending", "%s", err.Error())
	case errors.Is(err, approval.ErrSelfDecision):
		return errf(http.StatusForbidden, "self_decision", "you cannot decide your own request")
	case errors.Is(err, approval.ErrNotDecider), errors.Is(err, store.ErrNotFound):
		return errNotFound
	case errors.Is(err, approval.ErrConflict):
		return errf(http.StatusConflict, "conflict", "the request has changed (already decided, moved to another level, or cancelled); reload it")
	case errors.Is(err, approval.ErrNotYourTurn):
		return errf(http.StatusConflict, "not_your_turn", "the request is still waiting for an earlier level")
	}
	return err
}

type submitReq struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Reason  string          `json:"reason"`
}

// submitApproval 提交提额或新 Key 申请（R7、R11）。
func (s *Server) submitApproval(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) {
		return
	}
	var req submitReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.d.Approvals.Submit(r.Context(), actorOf(p), approval.Submission{Kind: req.Kind, Payload: req.Payload, Reason: req.Reason})
	if err != nil {
		s.fail(w, r, approvalError(err))
		return
	}
	writeJSON(w, http.StatusCreated, s.approvalView(r.Context(), res, p, false))
}

// approvalItem 是申请加上查看者相关的字段。
type approvalItem struct {
	*approval.Request
	TeamName  string `json:"team_name,omitempty"`
	CanDecide bool   `json:"can_decide"`
	CanCancel bool   `json:"can_cancel"`
	// RequesterUsage 只给审批人看：申请人今天与近 7 天的用量（R16）。
	RequesterUsage *requesterUsage `json:"requester_usage,omitempty"`
}

type requesterUsage struct {
	Today     ledger.DayUsage   `json:"today"`
	Last7Days []ledger.DayUsage `json:"last_7_days"`
}

func (s *Server) approvalView(ctx context.Context, req *approval.Request, p store.Principal, withUsage bool) approvalItem {
	item := approvalItem{Request: req, CanDecide: approval.CanDecideNow(actorOf(p), req),
		CanCancel: req.Status == approval.StatusPending && req.RequesterID == p.ID}
	if req.TeamID != "" {
		_ = s.d.Store.R.QueryRowContext(ctx, `SELECT name FROM teams WHERE id = ?`, req.TeamID).Scan(&item.TeamName)
	}
	if withUsage && req.RequesterID != p.ID {
		if from, to, err := s.dayRange(7); err == nil {
			if days, err := s.d.Ledger.DailyUsage(ctx, req.RequesterID, from, to); err == nil && len(days) > 0 {
				item.RequesterUsage = &requesterUsage{Today: days[len(days)-1], Last7Days: days}
			}
		}
	}
	return item
}

// listApprovals 返回申请列表：view=mine（默认，AI 用户自己的申请）、pending（轮到我审批的）、history（我决定过的）。
func (s *Server) listApprovals(w http.ResponseWriter, r *http.Request, p store.Principal) {
	view := r.URL.Query().Get("view")
	if view == "" {
		view = "mine"
	}
	pg, err := parsePage(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var list []*approval.Request
	switch view {
	case "mine":
		if !s.requireAIUser(w, r, p) {
			return
		}
		status := r.URL.Query().Get("status")
		switch status {
		case "", approval.StatusPending, approval.StatusApproved, approval.StatusRejected, approval.StatusCancelled:
		default:
			s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "unknown status %q", status))
			return
		}
		list, err = s.d.Approvals.ListMine(r.Context(), p.ID, status, pg.Limit)
	case "pending", "history":
		if !approverRoles[p.Role] {
			s.fail(w, r, errForbidden)
			return
		}
		if view == "pending" {
			list, err = s.d.Approvals.ListPending(r.Context(), actorOf(p), pg.Limit)
		} else {
			list, err = s.d.Approvals.ListDecidedBy(r.Context(), actorOf(p), pg.Limit)
		}
	default:
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "view must be mine, pending or history"))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items := make([]approvalItem, 0, len(list))
	for _, req := range list {
		items = append(items, s.approvalView(r.Context(), req, p, view == "pending"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"view": view, "items": items})
}

// getApproval 返回申请详情：申请人本人，或能决定其中任何一步的审批人；其他人 404。
func (s *Server) getApproval(w http.ResponseWriter, r *http.Request, p store.Principal) {
	req, err := s.d.Approvals.Get(r.Context(), r.PathValue("id"))
	if err == nil && !approval.CanView(actorOf(p), req) {
		err = store.ErrNotFound
	}
	if err != nil {
		s.fail(w, r, approvalError(err))
		return
	}
	writeJSON(w, http.StatusOK, s.approvalView(r.Context(), req, p, true))
}

type decideReq struct {
	Comment string `json:"comment"`
	Reason  string `json:"reason"`
	// Step 是页面上看到的步骤号（可选）：与当前步骤不一致时返回冲突，避免“看着第一步、点在第二步上”。
	Step *int `json:"step"`
}

func (s *Server) approveRequest(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.decide(w, r, p, approval.DecisionApprove)
}

func (s *Server) rejectRequest(w http.ResponseWriter, r *http.Request, p store.Principal) {
	s.decide(w, r, p, approval.DecisionReject)
}

// decide 对申请的当前步骤作出决定（R13、R14）；最后一级通过时生效，新 Key 在事务提交后立即尝试签发一次。
func (s *Server) decide(w http.ResponseWriter, r *http.Request, p store.Principal, decision string) {
	var req decideReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	comment := req.Comment
	if decision == approval.DecisionReject {
		comment = req.Reason
		if comment == "" {
			comment = req.Comment
		}
	}
	res, err := s.d.Approvals.Decide(r.Context(), actorOf(p), r.PathValue("id"), decision, comment, req.Step)
	if err != nil {
		switch {
		case errors.Is(err, approval.ErrQuotaExtraLimit):
			// 生效时才发现超过上限（期间另一个提额已经生效）：申请仍停在最后一步，可以驳回。
			s.fail(w, r, errf(http.StatusConflict, "quota_extra_limit", "%s", err.Error()))
		case errors.Is(err, approval.ErrNotAIUser):
			s.fail(w, r, errf(http.StatusConflict, "requester_inactive", "the requester is no longer an active member of a department; reject the request instead"))
		default:
			s.fail(w, r, approvalError(err))
		}
		return
	}
	if res.IssueGrantID != "" {
		if err := s.d.Robot.IssueNow(r.Context(), res.IssueGrantID); err != nil {
			s.warn("synchronous issue of grant %s failed, the robot will retry: %v", res.IssueGrantID, err)
		}
	}
	writeJSON(w, http.StatusOK, s.approvalView(r.Context(), res.Request, p, false))
}

// cancelRequest 撤回自己仍在审批中的申请（R15）。
func (s *Server) cancelRequest(w http.ResponseWriter, r *http.Request, p store.Principal) {
	res, err := s.d.Approvals.Cancel(r.Context(), actorOf(p), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, approvalError(err))
		return
	}
	writeJSON(w, http.StatusOK, s.approvalView(r.Context(), res, p, false))
}
