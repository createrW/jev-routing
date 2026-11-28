package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

// HTTPTransportPostHook 是 Finalize 的主触发点：非流式在最终响应之后运行，流式在流结束后由 completer 运行。
// 它永不返回错误：返回错误会替换非流式响应或在 [DONE] 前注入 SSE 错误帧（KTD3）。
func (p *Plugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, _ *schemas.HTTPRequest, _ *schemas.HTTPResponse) error {
	if id := requestIDFromCtx(ctx); id != "" {
		p.finalize(id, "post_hook")
	}
	return nil
}

// finalize 汇总 attempt 证据并调用账本的 Finalize（唯一结算决策点）。它可能被 HTTPTransportPostHook、
// 流式终态定时器与响应头钩子同时触发：进程内只执行一次，账本本身也幂等。
// 使用与客户端请求解耦的 context：客户端断开不应让结算回滚。
func (p *Plugin) finalize(id, trigger string) {
	st := p.mgr.Get(id)
	if st == nil {
		return
	}
	st.mu.Lock()
	skip := !st.Admitted || st.finalized
	st.mu.Unlock()
	if skip || !st.finalizing.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := p.finalizeWithRetry(ctx, id, p.evidence(st))
	if err != nil {
		// 预留保持 held，由清扫器兜底；允许后续触发点重试。
		p.errorf("finalize %s (%s) failed: %v", id, trigger, err)
		st.mu.Lock()
		delay := st.retryDelay
		if delay <= 0 {
			delay = p.d.FinalizeRetryInitial
		}
		st.retryDelay = min(delay*2, p.d.FinalizeRetryMax)
		st.mu.Unlock()
		st.finalizing.Store(false)
		p.scheduleFinalizeRetry(id, delay)
		return
	}
	st.mu.Lock()
	st.finalized, st.finalState, st.settled, st.finalizedAt = true, res.State, res.SettledMicros, p.d.Now()
	st.mu.Unlock()
	// 结算成功：不会再发起任何 provider 调用，归还在途名额。
	p.mgr.Done(st)
	if err := p.completeTrace(ctx, st, res); err != nil {
		p.warn("complete trace %s: %v", id, err)
	}
}

// evidence 把已登记 attempt 的终态证据转换为账本输入；已登记却没有终态的 attempt 不提供证据，
// 账本会把它按未知处理（宁可冻结也不漏记）。
func (p *Plugin) evidence(st *reqState) []ledger.AttemptEvidence {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []ledger.AttemptEvidence
	for _, a := range st.sortedAttempts() {
		if !a.Registered || !a.Terminal {
			continue
		}
		e := ledger.AttemptEvidence{AttemptNo: a.No, UsageState: a.UsageState, Outcome: a.Outcome, StatusCode: a.StatusCode,
			ErrorCode: a.ErrorCode, UsageEstimated: a.UsageEstimated, BifrostLogID: a.logID}
		if a.UsageState == ledger.UsageReported {
			e.PromptTokens, e.CompletionTokens = a.PromptTokens, a.CompletionTokens
		}
		if a.UsageState == ledger.UsageAmbiguous {
			// 已交付输出估算：按字节数 / 2 的保守上界，与 Bifrost 的估算取较大者。
			d := max((a.DeliveredBytes+1)/2, a.EstimatedOutput)
			e.DeliveredOutputTokensEst = &d
		}
		if !a.FirstContentAt.IsZero() {
			t := a.FirstContentAt
			e.FirstContentAt = &t
		}
		if !a.CompletedAt.IsZero() {
			t := a.CompletedAt
			e.CompletedAt = &t
		}
		out = append(out, e)
	}
	return out
}

func (p *Plugin) finalizeWithRetry(ctx context.Context, id string, ev []ledger.AttemptEvidence) (*ledger.FinalizeResult, error) {
	req := ledger.FinalizeRequest{ReservationID: id, Attempts: ev}
	froze := false
	backoff := 50 * time.Millisecond
	for i := 0; ; i++ {
		res, err := p.d.Ledger.Finalize(ctx, req)
		switch {
		case err == nil:
			return res, nil
		case !froze && (errors.Is(err, ledger.ErrInvalidEvidence) || errors.Is(err, ledger.ErrAttemptNotRegistered)):
			// 证据非法：不带证据重试，已登记的 attempt 一律冻结为未知并打开对账项。
			p.errorf("invalid evidence for %s: %v; freezing as unknown", id, err)
			req, froze = ledger.FinalizeRequest{ReservationID: id, DefaultAmbiguousReason: "invalid_evidence"}, true
		case errors.Is(err, store.ErrBusy) && i < 5:
			select {
			case <-time.After(backoff):
				backoff *= 2
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			return nil, err
		}
	}
}

// scheduleFinalizeRetry 在 Finalize 失败后退避重试。状态已结算、已被删除或插件已停止时 finalize 自行退出，不再重试。
func (p *Plugin) scheduleFinalizeRetry(id string, delay time.Duration) {
	time.AfterFunc(delay, func() {
		select {
		case <-p.stop:
			return
		default:
		}
		p.finalize(id, "retry")
	})
}
