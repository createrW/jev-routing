package gateway

import (
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// 响应头（KTD13）。
const (
	HeaderRequestID   = "x-jev-request-id"
	HeaderRouteSource = "x-jev-route-source"
	HeaderTargetModel = "x-jev-target-model"
	HeaderServedModel = "x-jev-served-model"
	HeaderFallbacks   = "x-jev-fallbacks"
	HeaderRejectCode  = "x-jev-reject-code"
)

// HTTPTransportResponseHeadersHook 在响应头提交前写入 x-jev-* 头，包括 Gate 自己的拒绝。
// 它也是 Finalize 的触发点之一：非流式响应到这里已经完整；后续插件在 PreHook 短路时
// LLM 钩子与 HTTPTransportPostHook 都不会运行，只有这个钩子仍然执行（U4 实测）。
func (p *Plugin) HTTPTransportResponseHeadersHook(ctx *schemas.BifrostContext, _ *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
	id := requestIDFromCtx(ctx)
	if id == "" || resp == nil {
		return nil
	}
	// 上游 tracer 在插件运行之前就按客户端头或随机 uuid 设置了这两个头，改写为与日志一致的 id。
	resp.SetHeader(HeaderRequestID, id)
	resp.SetHeader("x-request-id", id)
	resp.SetHeader("x-bifrost-request-id", id)
	if code, _ := ctx.Value(ctxKeyReject).(string); code != "" {
		resp.SetHeader(HeaderRejectCode, code)
	}
	st := p.mgr.Get(id)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	source := st.Decision.Source
	var target, fallbacks string
	if len(st.Chain) > 0 {
		target = st.Chain[0].Model
		names := make([]string, 0, len(st.Chain)-1)
		for _, a := range st.Chain[1:] {
			names = append(names, a.Model)
		}
		fallbacks = strings.Join(names, ",")
	}
	served := st.servedModel()
	registered := 0
	for _, a := range st.sortedAttempts() {
		if a.Registered {
			registered++
			if served == "" && st.Stream {
				// 流式响应头提交时可能还没有内容 chunk；部分输出之后不会再切换模型，当前 attempt 即服务模型。
				served = a.Model
			}
		}
	}
	admitted, stream := st.Admitted, st.Stream
	st.mu.Unlock()
	if source != "" {
		resp.SetHeader(HeaderRouteSource, source)
	}
	if target != "" {
		resp.SetHeader(HeaderTargetModel, target)
		resp.SetHeader(HeaderFallbacks, fallbacks)
	}
	if served != "" {
		resp.SetHeader(HeaderServedModel, served)
	}
	if admitted && (!stream || registered == 0) {
		p.finalize(id, "headers_hook")
	}
	return nil
}
