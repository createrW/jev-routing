package gateway

import (
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/ledger"
)

// attempt 结果（写入 attempts.outcome 与对账项原因）。
const (
	outcomeSuccess        = "success"
	outcomeGuardRejected  = "guard_rejected"
	outcomeBifrostDenied  = "bifrost_denied"
	outcomeProviderError  = "provider_error"
	outcomeBilledError    = "provider_error_billed"
	outcomeMidstreamError = "midstream_error"
	outcomeDisconnect     = "client_disconnect"
	outcomeTimeout        = "timeout"
	outcomeNoUsage        = "no_usage"
	outcomeEstimatedUsage = "estimated_usage"
)

// governanceDenials 是 Bifrost governance 在 PreLLMHook 中拒绝时使用的错误类型：请求从未发往 provider。
var governanceDenials = map[string]bool{
	"virtual_key_required": true, "access_not_found": true, "access_blocked": true, "model_blocked": true,
	"provider_blocked": true, "budget_exceeded": true, "rate_limited": true, "token_limited": true,
	"request_limited": true, "mcp_tool_blocked": true,
}

// PostLLMHook 只收集证据（KTD3）：每个 attempt 运行，流式时每个 chunk 运行；从不结算或释放。
// 流式终态之后启动短延迟的兜底 Finalize。
func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	st := p.mgr.Get(requestIDFromCtx(ctx))
	if st == nil {
		return resp, bifrostErr, nil
	}
	fb := fallbackIndex(ctx)
	final := bifrost.IsFinalChunk(ctx)
	now := p.d.Now()
	logID := st.ID
	if v, ok := ctx.Value(schemas.BifrostContextKeyFallbackRequestID).(string); ok && v != "" && fb > 0 {
		logID = v
	}
	st.mu.Lock()
	a := st.attempt(fb)
	if !a.Registered {
		// Attempt Guard 拒绝的 attempt 没有登记，也就从未发出；不计证据。
		st.mu.Unlock()
		return resp, bifrostErr, nil
	}
	a.logID = logID
	stream := st.Stream
	if resp != nil {
		collectResponse(a, resp, stream, final, now)
	}
	if bifrostErr != nil {
		collectError(a, bifrostErr, now)
	}
	arm := stream && a.Terminal && !st.timerArmed
	if arm {
		st.timerArmed = true
	}
	st.mu.Unlock()
	p.mgr.Touch(st)
	if arm {
		p.armStreamTimer(st.ID)
	}
	return resp, bifrostErr, nil
}

// armStreamTimer 启动兜底 Finalize 定时器。到期时若仍有已登记但未终态的 attempt（例如主 attempt
// 起始即失败后 Bifrost 正在跑 fallback），说明请求还在进行，不能此时结算，否则后续 attempt 的用量会被冻结为未知；
// 此时顺延一个周期，真正结束由 HTTPTransportPostHook 或后续终态再触发；顺延不超过 StreamFinalizeMaxWait。
func (p *Plugin) armStreamTimer(id string) {
	// 定时器按真实时间触发，上限也用真实时间计算（与注入的账本时钟无关）。
	p.armStreamTimerUntil(id, time.Now().Add(p.d.StreamFinalizeMaxWait))
}

func (p *Plugin) armStreamTimerUntil(id string, deadline time.Time) {
	time.AfterFunc(p.d.StreamFinalizeDelay, func() {
		st := p.mgr.Get(id)
		if st == nil {
			return
		}
		st.mu.Lock()
		inflight := !st.finalized
		if inflight {
			inflight = false
			for _, a := range st.Attempts {
				if a.Registered && !a.Terminal {
					inflight = true
					break
				}
			}
		}
		st.mu.Unlock()
		if inflight && time.Now().Before(deadline) {
			p.armStreamTimerUntil(id, deadline)
			return
		}
		p.finalize(id, "stream_timer")
	})
}

func collectResponse(a *attemptState, resp *schemas.BifrostResponse, stream, final bool, now time.Time) {
	cr := resp.ChatResponse
	if cr == nil {
		return
	}
	for _, ch := range cr.Choices {
		if ch.ChatStreamResponseChoice != nil && ch.ChatStreamResponseChoice.Delta != nil {
			d := ch.ChatStreamResponseChoice.Delta
			n := strLen(d.Content) + strLen(d.Reasoning) + strLen(d.Refusal)
			if n > 0 {
				a.DeliveredBytes += int64(n)
				if a.FirstContentAt.IsZero() {
					a.FirstContentAt = now
				}
			}
		}
	}
	if u := cr.Usage; u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0) {
		a.PromptTokens, a.CompletionTokens, a.UsageEstimated = int64(u.PromptTokens), int64(u.CompletionTokens), u.Estimation != nil
	}
	if stream && !final {
		return
	}
	a.Terminal, a.CompletedAt, a.StatusCode = true, now, 200
	switch {
	case a.PromptTokens == 0 && a.CompletionTokens == 0:
		// 正常结束却没有 usage：未知，而不是按 0 结算（KTD6）。
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeNoUsage
	case a.UsageEstimated:
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeEstimatedUsage
	default:
		a.UsageState, a.Outcome = ledger.UsageReported, outcomeSuccess
	}
}

// collectError 按 KTD6 终态矩阵与 U4 语义表判定失败 attempt 的 usage_state。
func collectError(a *attemptState, e *schemas.BifrostError, now time.Time) {
	a.Terminal, a.CompletedAt = true, now
	if e.StatusCode != nil {
		a.StatusCode = *e.StatusCode
	}
	typ := ""
	if e.Type != nil {
		typ = *e.Type
	}
	if typ == "" && e.Error != nil && e.Error.Type != nil {
		typ = *e.Error.Type
	}
	a.ErrorCode = typ
	billed := e.ExtraFields.BilledUsage
	hasBilled := billed != nil && (billed.PromptTokens > 0 || billed.CompletionTokens > 0)
	switch {
	case typ == CodeRouteNotApproved:
		a.UsageState, a.Outcome = ledger.UsageNoneDefinitive, outcomeGuardRejected
	case governanceDenials[typ]:
		a.UsageState, a.Outcome = ledger.UsageNoneDefinitive, outcomeBifrostDenied
	case typ == "request_cancelled" || a.StatusCode == 499:
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeDisconnect
	case typ == "request_timed_out" || a.StatusCode == 504 || a.StatusCode == 408:
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeTimeout
	case hasBilled && billed.Estimation == nil:
		a.UsageState, a.Outcome = ledger.UsageReported, outcomeBilledError
		a.PromptTokens, a.CompletionTokens = int64(billed.PromptTokens), int64(billed.CompletionTokens)
	case hasBilled:
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeEstimatedUsage
	case a.DeliveredBytes > 0:
		a.UsageState, a.Outcome = ledger.UsageAmbiguous, outcomeMidstreamError
	default:
		// provider 在任何内容之前返回错误且没有回报 usage：没有费用。
		a.UsageState, a.Outcome = ledger.UsageNoneDefinitive, outcomeProviderError
	}
	if hasBilled && billed.Estimation != nil {
		a.EstimatedOutput = int64(billed.CompletionTokens)
	}
}

func strLen(s *string) int {
	if s == nil {
		return 0
	}
	return len(*s)
}
