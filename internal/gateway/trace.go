package gateway

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"jevrouting/internal/ledger"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// traceSnapshot 是准入（或拒绝）时写入 request_traces 的决策快照（KTD13）。只存长度与估算，不存内容。
type traceSnapshot struct {
	Endpoint        string
	Stream          bool
	RequestedModel  string
	PromptBytes     int
	PromptTokensEst int64
	ReceivedAt      time.Time
	Decision        router.Decision
	Candidates      []policy.Candidate
	Excluded        []policy.Exclusion
	Target          string
	Fallbacks       []string
	Reserve         int64
	MaxOutput       int64
	Downgraded      bool
	// Floor 是能力下限记录（计划 2026-11-27-002 KTD6）；未触发时为 nil，写入 candidates_json 为 null。
	Floor *policy.Floor
}

type traceCandidate struct {
	Model         string   `json:"model"`
	Tier          string   `json:"tier"`
	ReserveMicros int64    `json:"reserve_micros"`
	Fallbacks     []string `json:"fallbacks,omitempty"`
}

type traceExclusion struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// insertTrace 写入准入或拒绝的追踪行。
func (p *Plugin) insertTrace(ctx context.Context, id string, g *store.GrantInfo, s *traceSnapshot, rej *gwError) error {
	cands := make([]traceCandidate, 0, len(s.Candidates))
	for _, c := range s.Candidates {
		cands = append(cands, traceCandidate{Model: c.Model, Tier: string(c.Tier), ReserveMicros: c.ReserveMicros, Fallbacks: c.Fallbacks()})
	}
	excl := make([]traceExclusion, 0, len(s.Excluded))
	for _, e := range s.Excluded {
		excl = append(excl, traceExclusion{Model: e.Model, Reason: e.Reason(), Detail: e.Detail})
	}
	candJSON, _ := json.Marshal(map[string]any{"candidates": cands, "excluded": excl, "budget_downgrade": s.Downgraded,
		"capability_floor": s.Floor})
	var fallbacksJSON, jevJSON any
	if s.Target != "" {
		fb := s.Fallbacks
		if fb == nil {
			fb = []string{}
		}
		b, _ := json.Marshal(fb)
		fallbacksJSON = string(b)
	}
	if s.Decision.Jev != nil {
		b, _ := json.Marshal(s.Decision.Jev)
		jevJSON = string(b)
	}
	decision, rejStatus, rejCode := "admitted", any(nil), any(nil)
	if rej != nil {
		decision, rejStatus, rejCode = "rejected", rej.Status, rej.Code
	}
	stream := 0
	if s.Stream {
		stream = 1
	}
	sent := 0
	if s.Decision.JevContentSent {
		sent = 1
	}
	// team_id 是请求时人员所在团队的快照（团队负责人按它看本团队的请求，计划 003 的 R4）。
	_, err := p.d.Store.W.ExecContext(ctx, `INSERT INTO request_traces (jev_request_id, grant_id, principal_id, team_id, department_id, received_at,
		endpoint, stream, requested_model, strategy, route_source, route_reason, desired_tier, target_model, fallbacks_json, candidates_json,
		jev_json, jev_content_sent, jev_chars_sent, routing_cost_micros, reserve_micros, prompt_bytes, prompt_tokens_est, max_output_tokens,
		decision, reject_status, reject_code, bifrost_request_id, content_logged)
		VALUES (?, ?, ?, (SELECT team_id FROM principals WHERE id = ?), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		id, g.ID, g.PrincipalID, g.PrincipalID, g.DepartmentID, store.Millis(s.ReceivedAt),
		s.Endpoint, stream, nullable(truncateUTF8(s.RequestedModel, maxModelBytes)), nullable(string(s.Decision.Strategy)), nullable(s.Decision.Source), nullable(s.Decision.Reason),
		nullable(string(s.Decision.DesiredTier)), nullable(s.Target), fallbacksJSON, string(candJSON),
		jevJSON, sent, s.Decision.JevCharsSent, s.Decision.RoutingCostMicros, nullableInt(s.Reserve), s.PromptBytes, s.PromptTokensEst, nullableInt(s.MaxOutput),
		decision, rejStatus, rejCode, id)
	return err
}

// completeTrace 在 Finalize 之后补充实际服务模型、attempt 数、耗时、费用与结算状态（U18）。
func (p *Plugin) completeTrace(ctx context.Context, st *reqState, res *ledger.FinalizeResult) error {
	st.mu.Lock()
	served := st.servedModel()
	registered := 0
	var firstContent time.Time
	for _, a := range st.sortedAttempts() {
		if a.Registered {
			registered++
		}
		if !a.FirstContentAt.IsZero() && (firstContent.IsZero() || a.FirstContentAt.Before(firstContent)) {
			firstContent = a.FirstContentAt
		}
	}
	received, reason := st.ReceivedAt, st.rejectReason
	st.mu.Unlock()
	if reason == "" {
		reason = outcomeReason(st)
	}
	now := p.d.Now()
	var ttft any
	if !firstContent.IsZero() {
		ttft = firstContent.Sub(received).Milliseconds()
	}
	var cost any
	if res.State == ledger.StateSettled || res.State == ledger.StateReleased {
		cost = res.SettledMicros
	}
	_, err := p.d.Store.W.ExecContext(ctx, `UPDATE request_traces SET served_model = ?, attempts_count = ?, latency_ms = ?, ttft_ms = ?,
		cost_micros = ?, settlement_state = ?, reject_code = coalesce(?, reject_code), completed_at = ? WHERE jev_request_id = ?`,
		nullable(served), registered, now.Sub(received).Milliseconds(), ttft, cost, res.State, nullable(reason), store.Millis(now), st.ID)
	return err
}

// outcomeReason 从 attempt 结果中提取追踪原因：被 Attempt Guard 短路记 route_not_approved，
// 被 Bifrost governance 在准入后拒绝记 bifrost_denied。
func outcomeReason(st *reqState) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	reason := ""
	for _, a := range st.sortedAttempts() {
		switch a.Outcome {
		case outcomeGuardRejected:
			return CodeRouteNotApproved
		case outcomeBifrostDenied:
			reason = "bifrost_denied"
		}
	}
	return reason
}

// truncateUTF8 把 s 截断到不超过 n 字节，且不切断多字节字符。
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
