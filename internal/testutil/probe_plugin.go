package testutil

import (
	"sync"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// ProbeMarkerKey 是探针默认在 ctx 中使用的 marker 键（字符串键，经 fasthttp user value 桥接时不丢失）。
const ProbeMarkerKey = "jev-probe-marker"

// ProbeEvent 是一次钩子调用的观察记录。
type ProbeEvent struct {
	Seq           int64
	At            time.Time
	Hook          string
	Path          string
	Marker        string
	LLMMarker     string
	RequestID     string
	FallbackIndex int
	Provider      string
	Model         string
	RequestType   string
	Status        int
	StreamEnd     bool
	ErrType       string
	ErrMessage    string
	HasUsage      bool
	UsagePrompt   int
	UsageComplete int
	HasBilled     bool
	BilledEstim   bool
	BilledPrompt  int
	BilledComple  int
	VKID          string
	RoutingLogs   int
}

// ProbePlugin 同时实现 HTTPTransportPlugin 与 LLMPlugin，只用于测试：记录每个钩子的调用顺序与可读字段，
// 并按开关改写请求、覆盖 request id、设置额外请求头或短路。
type ProbePlugin struct {
	PluginName string
	// MarkerKey 是本实例在 ctx 中使用的 marker 键（默认 ProbeMarkerKey）；多个探针实例必须各不相同。
	MarkerKey string
	// EchoMarkerHeader 非空时，在响应头中回显 marker，便于测试把请求与事件对应起来。
	EchoMarkerHeader string

	// RewriteBody 在 HTTPTransportPreHook 中改写请求体（返回 nil 表示不改）。
	RewriteBody func(path string, body []byte) []byte
	// OverrideRequestID 返回非空值时，在 HTTPTransportPreHook 中覆盖 ctx 的 request id。
	OverrideRequestID func(marker string) string
	// ShortCircuitPre 返回非空时在 HTTPTransportPreHook 中短路。
	ShortCircuitPre func(req *schemas.HTTPRequest) *schemas.HTTPResponse
	// ShortCircuitLLM 返回非空时在 PreLLMHook 中短路该 attempt。
	ShortCircuitLLM func(provider, model string, fallbackIndex int) *schemas.BifrostError
	// LLMExtraHeaders 在 PreLLMHook 中写入 ctx 额外请求头（转发给 provider）。
	LLMExtraHeaders func(marker string) map[string][]string
	// LLMDimensions 在 PreLLMHook 中写入 ctx dimensions（进入 Bifrost 日志 metadata）。
	LLMDimensions func(marker string) map[string]string
	// RoutingLog 非空时在 PreLLMHook（attempt 0）中追加一条 routing engine 日志。
	RoutingLog func(marker string) string
	// RoutingLogPre 非空时在 HTTPTransportPreHook 中追加一条 routing engine 日志。
	RoutingLogPre func(marker string) string
	// ResponseHeaders 在 HTTPTransportResponseHeadersHook 中设置。
	ResponseHeaders map[string]string

	mu     sync.Mutex
	seq    int64
	events []ProbeEvent
	nextID int64
}

var (
	_ schemas.HTTPTransportPlugin = (*ProbePlugin)(nil)
	_ schemas.LLMPlugin           = (*ProbePlugin)(nil)
)

// GetName 实现 BasePlugin。
func (p *ProbePlugin) GetName() string {
	if p.PluginName == "" {
		return "jev-probe"
	}
	return p.PluginName
}

func (p *ProbePlugin) markerKey() string {
	if p.MarkerKey == "" {
		return ProbeMarkerKey
	}
	return p.MarkerKey
}

func (p *ProbePlugin) llmMarkerKey() string { return p.markerKey() + "-llm" }

// Cleanup 实现 BasePlugin。
func (p *ProbePlugin) Cleanup() error { return nil }

func (p *ProbePlugin) record(e ProbeEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	e.Seq = p.seq
	e.At = time.Now()
	p.events = append(p.events, e)
}

// Events 返回全部事件副本。
func (p *ProbePlugin) Events() []ProbeEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ProbeEvent(nil), p.events...)
}

// EventsFor 返回某个 marker 的事件。
func (p *ProbePlugin) EventsFor(marker string) []ProbeEvent {
	var out []ProbeEvent
	for _, e := range p.Events() {
		if e.Marker == marker {
			out = append(out, e)
		}
	}
	return out
}

// Hooks 返回某个 marker 的钩子名序列。
func (p *ProbePlugin) Hooks(marker string) []string {
	var out []string
	for _, e := range p.EventsFor(marker) {
		out = append(out, e.Hook)
	}
	return out
}

// Reset 清空事件。
func (p *ProbePlugin) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = nil
}

func str(ctx *schemas.BifrostContext, key any) string {
	if v, ok := ctx.Value(key).(string); ok {
		return v
	}
	return ""
}

func fallbackIndex(ctx *schemas.BifrostContext) int {
	if v, ok := ctx.Value(schemas.BifrostContextKeyFallbackIndex).(int); ok {
		return v
	}
	return -1
}

// HTTPTransportPreAuthHook 实现 HTTPTransportPlugin。
func (p *ProbePlugin) HTTPTransportPreAuthHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	p.record(ProbeEvent{Hook: "http_pre_auth", Path: req.Path})
	return nil, nil
}

// HTTPTransportPreHook 实现 HTTPTransportPlugin。
func (p *ProbePlugin) HTTPTransportPreHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	p.mu.Lock()
	p.nextID++
	marker := "m" + itoa(p.nextID)
	p.mu.Unlock()
	ctx.SetValue(p.markerKey(), marker)
	ev := ProbeEvent{Hook: "http_pre", Path: req.Path, Marker: marker, RequestID: req.CaseInsensitiveHeaderLookup("x-request-id")}
	if p.OverrideRequestID != nil {
		if id := p.OverrideRequestID(marker); id != "" {
			ctx.SetValue(schemas.BifrostContextKeyRequestID, id)
			ev.RequestID = id
		}
	}
	if p.RewriteBody != nil && req.Body != nil {
		if b := p.RewriteBody(req.Path, req.Body); b != nil {
			req.Body = b
		}
	}
	if p.RoutingLogPre != nil {
		if msg := p.RoutingLogPre(marker); msg != "" {
			ctx.AppendRoutingEngineLog("jev-probe", schemas.LogLevelInfo, msg)
		}
	}
	p.record(ev)
	if p.ShortCircuitPre != nil {
		if resp := p.ShortCircuitPre(req); resp != nil {
			return resp, nil
		}
	}
	return nil, nil
}

// HTTPTransportPostHook 实现 HTTPTransportPlugin。
func (p *ProbePlugin) HTTPTransportPostHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponse) error {
	ev := ProbeEvent{Hook: "http_post", Path: req.Path, Marker: str(ctx, p.markerKey()), LLMMarker: str(ctx, p.llmMarkerKey()),
		RequestID: str(ctx, schemas.BifrostContextKeyRequestID)}
	if resp != nil {
		ev.Status = resp.StatusCode
	}
	p.record(ev)
	return nil
}

// HTTPTransportResponseHeadersHook 实现 HTTPTransportPlugin。
func (p *ProbePlugin) HTTPTransportResponseHeadersHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, resp *schemas.HTTPResponseMetadata) error {
	ev := ProbeEvent{Hook: "resp_headers", Path: req.Path, Marker: str(ctx, p.markerKey())}
	if resp != nil {
		ev.Status = resp.StatusCode
		for k, v := range p.ResponseHeaders {
			resp.SetHeader(k, v)
		}
		if p.EchoMarkerHeader != "" && ev.Marker != "" {
			resp.SetHeader(p.EchoMarkerHeader, ev.Marker)
		}
	}
	p.record(ev)
	return nil
}

// HTTPTransportStreamChunkHook 实现 HTTPTransportPlugin。
func (p *ProbePlugin) HTTPTransportStreamChunkHook(ctx *schemas.BifrostContext, req *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	p.record(ProbeEvent{Hook: "stream_chunk", Path: req.Path, Marker: str(ctx, p.markerKey())})
	return chunk, nil
}

// PreRequestHook 实现 LLMPlugin。
func (p *ProbePlugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	p.record(ProbeEvent{Hook: "pre_request", Marker: str(ctx, p.markerKey()), RequestID: str(ctx, schemas.BifrostContextKeyRequestID),
		RequestType: string(req.RequestType)})
	return nil
}

// PreLLMHook 实现 LLMPlugin。
func (p *ProbePlugin) PreLLMHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	marker := str(ctx, p.markerKey())
	provider, model, _ := req.GetRequestFields()
	fb := fallbackIndex(ctx)
	ctx.SetValue(p.llmMarkerKey(), "llm-"+marker)
	if p.LLMExtraHeaders != nil {
		if h := p.LLMExtraHeaders(marker); h != nil {
			ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, h)
		}
	}
	if p.LLMDimensions != nil {
		if d := p.LLMDimensions(marker); d != nil {
			merged := map[string]string{}
			if old, ok := ctx.Value(schemas.BifrostContextKeyDimensions).(map[string]string); ok {
				for k, v := range old {
					merged[k] = v
				}
			}
			for k, v := range d {
				merged[k] = v
			}
			ctx.SetValue(schemas.BifrostContextKeyDimensions, merged)
		}
	}
	if p.RoutingLog != nil && fb == 0 {
		if msg := p.RoutingLog(marker); msg != "" {
			ctx.AppendRoutingEngineLog("jev-probe", schemas.LogLevelInfo, msg)
		}
	}
	p.record(ProbeEvent{Hook: "pre_llm", Marker: marker, RequestID: str(ctx, schemas.BifrostContextKeyRequestID), FallbackIndex: fb,
		Provider: string(provider), Model: model, RequestType: string(req.RequestType)})
	if p.ShortCircuitLLM != nil {
		if e := p.ShortCircuitLLM(string(provider), model, fb); e != nil {
			return req, &schemas.LLMPluginShortCircuit{Error: e}, nil
		}
	}
	return req, nil, nil
}

// PostLLMHook 实现 LLMPlugin。
func (p *ProbePlugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	ev := ProbeEvent{Hook: "post_llm", Marker: str(ctx, p.markerKey()), RequestID: str(ctx, schemas.BifrostContextKeyRequestID),
		FallbackIndex: fallbackIndex(ctx), StreamEnd: bifrost.IsFinalChunk(ctx)}
	if vk, ok := ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID).(string); ok {
		ev.VKID = vk
	}
	ev.RoutingLogs = len(ctx.GetRoutingEngineLogs())
	if resp != nil {
		ef := resp.GetExtraFields()
		if ef != nil {
			ev.Provider, ev.Model, ev.RequestType = string(ef.Provider), ef.OriginalModelRequested, string(ef.RequestType)
		}
		if resp.ChatResponse != nil && resp.ChatResponse.Usage != nil {
			u := resp.ChatResponse.Usage
			ev.HasUsage, ev.UsagePrompt, ev.UsageComplete = true, u.PromptTokens, u.CompletionTokens
		}
	}
	if bifrostErr != nil {
		ev.Provider, ev.Model, ev.RequestType = string(bifrostErr.ExtraFields.Provider), bifrostErr.ExtraFields.OriginalModelRequested, string(bifrostErr.ExtraFields.RequestType)
		if bifrostErr.StatusCode != nil {
			ev.Status = *bifrostErr.StatusCode
		}
		if bifrostErr.Type != nil {
			ev.ErrType = *bifrostErr.Type
		}
		if bifrostErr.Error != nil {
			if ev.ErrType == "" && bifrostErr.Error.Type != nil {
				ev.ErrType = *bifrostErr.Error.Type
			}
			ev.ErrMessage = bifrostErr.Error.Message
		}
		if u := bifrostErr.ExtraFields.BilledUsage; u != nil {
			ev.HasBilled, ev.BilledPrompt, ev.BilledComple = true, u.PromptTokens, u.CompletionTokens
			ev.BilledEstim = u.Estimation != nil
		}
	}
	p.record(ev)
	return resp, bifrostErr, nil
}

func itoa(n int64) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	return string(b[i:])
}
