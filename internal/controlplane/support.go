package controlplane

import (
	"errors"
	"net/http"
	"strconv"

	"jevrouting/internal/store"
	"jevrouting/internal/support"
)

type askReq struct {
	ThreadID string `json:"thread_id"`
	Question string `json:"question"`
}

// supportError 把问答服务的错误映射为 API 错误。
func (s *Server) supportError(w http.ResponseWriter, r *http.Request, err error) {
	var limited *support.RateLimitedError
	switch {
	case errors.As(err, &limited):
		secs := retryAfterSeconds(limited.RetryAfter)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.fail(w, r, errf(http.StatusTooManyRequests, "rate_limited", "too many questions; retry in %d seconds", secs))
	case errors.Is(err, support.ErrEmptyQuestion), errors.Is(err, support.ErrInvalid):
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "%s", err.Error()))
	case errors.Is(err, support.ErrHandedOff):
		s.fail(w, r, errf(http.StatusConflict, "conflict", "the escalation has already been handed off"))
	default:
		s.fail(w, r, err)
	}
}

func (s *Server) requireSupport(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Support == nil {
		s.fail(w, r, errf(http.StatusServiceUnavailable, "unavailable", "the assistant is not available"))
		return false
	}
	return true
}

// supportAsk 向问答机器人提问（R20）：问题先去敏并截断到 500 字再保存，每人每分钟最多 20 个问题。
func (s *Server) supportAsk(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) || !s.requireSupport(w, r) {
		return
	}
	var req askReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	res, err := s.d.Support.Ask(support.WithLang(r.Context(), reqLang(r)), p, req.ThreadID, req.Question)
	if err != nil {
		s.supportError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// supportThreads 返回自己最近的会话（含消息与转人工记录）。
func (s *Server) supportThreads(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) || !s.requireSupport(w, r) {
		return
	}
	threads, err := s.d.Support.Threads(r.Context(), p.ID, 20)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if threads == nil {
		threads = []support.Thread{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": threads})
}

type escalateReq struct {
	Note string `json:"note"`
}

// supportEscalate 把自己的会话转人工；别人的会话返回 404。
func (s *Server) supportEscalate(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireAIUser(w, r, p) || !s.requireSupport(w, r) {
		return
	}
	var req escalateReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	esc, err := s.d.Support.Escalate(r.Context(), p, r.PathValue("id"), req.Note)
	if err != nil {
		s.supportError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, esc)
}

// adminSupport 是 AI 管理员的问答运营看板：近 N 天的问答统计、转人工队列与最近的会话。
func (s *Server) adminSupport(w http.ResponseWriter, r *http.Request, _ store.Principal) {
	if !s.requireSupport(w, r) {
		return
	}
	days := 7
	if r.URL.Query().Get("days") != "" {
		n, err := parseDays(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		days = n
	}
	view, err := s.d.Support.Admin(r.Context(), days)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type handoffReq struct {
	ExternalRef string `json:"external_ref"`
	Note        string `json:"note"`
}

// adminHandoff 把转人工记录标记为已转交（填写外部工单系统的编号，带审计）。人工处理在另一个系统里进行。
func (s *Server) adminHandoff(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !s.requireSupport(w, r) {
		return
	}
	var req handoffReq
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	esc, err := s.d.Support.Handoff(r.Context(), p, r.PathValue("id"), req.ExternalRef, req.Note)
	if err != nil {
		s.supportError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, esc)
}
