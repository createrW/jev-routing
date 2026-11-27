package gateway

import (
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/ledger"
	"jevrouting/internal/mockllm"
)

// PreLLMHook 是 Attempt Guard：每个 attempt 运行一次，是所有 LLM 调用的咽喉点，fail closed（KTD3、KTD17）。
// 找不到 Gate 的准入记录、请求类型不是 chat completion、或本 attempt 的模型不是已批准链的对应位置时，
// 一律短路为 403 route_not_approved 并禁止后续 fallback；通过时先持久化 attempt 行，再放行。
func (p *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	id := requestIDFromCtx(ctx)
	st := p.mgr.Get(id)
	if st == nil {
		return req, deny(http.StatusForbidden, CodeRouteNotApproved, "no admission record for this request"), nil
	}
	fb := fallbackIndex(ctx)
	provider, model, _ := req.GetRequestFields()
	full := string(provider) + "/" + model
	st.mu.Lock()
	admitted, chain := st.Admitted, st.Chain
	st.mu.Unlock()
	switch {
	case !admitted:
		return req, p.guardDeny(st, "request was not admitted"), nil
	case req.RequestType != schemas.ChatCompletionRequest && req.RequestType != schemas.ChatCompletionStreamRequest:
		return req, p.guardDeny(st, "only chat completions are permitted"), nil
	case fb < 0 || fb >= len(chain) || chain[fb].Model != full:
		return req, p.guardDeny(st, "attempt model is not in the approved route"), nil
	}
	if err := p.d.Ledger.RegisterAttempt(ctx, ledger.AttemptStart{ReservationID: id, AttemptNo: fb, Model: full}); err != nil {
		p.errorf("register attempt %s/%d: %v", id, fb, err)
		return req, deny(http.StatusServiceUnavailable, CodeLedgerUnavailable, "attempt could not be recorded"), nil
	}
	now := p.d.Now()
	st.mu.Lock()
	a := st.attempt(fb)
	a.Model, a.Registered, a.StartedAt = full, true, now
	source, grantID, dept := st.Decision.Source, st.Grant.ID, st.Grant.DepartmentID
	st.mu.Unlock()
	p.mgr.Touch(st)

	// 关联 id 随每个 attempt 转发给 provider（U4 实测：跨 fallback 保留）。
	ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{mockllm.CorrelationHeader: {id}})
	dims := map[string]string{}
	if old, ok := ctx.Value(schemas.BifrostContextKeyDimensions).(map[string]string); ok {
		for k, v := range old {
			dims[k] = v
		}
	}
	dims["jev_request_id"], dims["route_source"], dims["grant_id"], dims["department"] = id, source, grantID, dept
	ctx.SetValue(schemas.BifrostContextKeyDimensions, dims)
	return req, nil, nil
}

func (p *Plugin) guardDeny(st *reqState, msg string) *schemas.LLMPluginShortCircuit {
	st.mu.Lock()
	st.rejectReason = CodeRouteNotApproved
	st.mu.Unlock()
	return deny(http.StatusForbidden, CodeRouteNotApproved, msg)
}

// deny 构造禁止 fallback 的短路错误。
func deny(status int, code, msg string) *schemas.LLMPluginShortCircuit {
	return &schemas.LLMPluginShortCircuit{Error: &schemas.BifrostError{
		StatusCode:     &status,
		Type:           schemas.Ptr(code),
		AllowFallbacks: schemas.Ptr(false),
		Error:          &schemas.ErrorField{Type: schemas.Ptr(code), Code: schemas.Ptr(code), Message: msg},
	}}
}

func fallbackIndex(ctx *schemas.BifrostContext) int {
	if v, ok := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); ok {
		return v
	}
	return 0
}
