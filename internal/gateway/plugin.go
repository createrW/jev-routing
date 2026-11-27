// Package gateway 是嵌入 Bifrost 的网关插件（KTD3）：Gate 在 HTTPTransportPreHook 准入，
// Attempt Guard 在 PreLLMHook 守住每一次 LLM 调用，PostLLMHook 只收集证据，
// Finalize 是唯一的结算决策点。
package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"

	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/policy"
	"jevrouting/internal/router"
	"jevrouting/internal/store"
)

// PluginName 是插件在 Bifrost 中的名称。
const PluginName = "jev-gateway"

// ctx 键（字符串键，经 fasthttp user value 桥接时不丢失）。
const (
	ctxKeyRequestID = "jev-request-id"
	ctxKeyReject    = "jev-reject-code"
)

// Deps 是插件的依赖。
type Deps struct {
	Store    *store.Store
	Ledger   *ledger.Ledger
	Registry *models.Registry
	Router   *router.Router
	Policy   policy.Settings
	// DefaultStrategy 是 auto 请求的默认路由策略。
	DefaultStrategy router.Strategy
	// DevMode 只来自环境变量；只有 dev 模式下 x-jev-strategy 与 x-jev-mock-fault 才生效（KTD11）。
	DevMode bool
	Now     func() time.Time
	Logger  schemas.Logger
	// ManagerCapacity 是每请求状态容量。
	ManagerCapacity int
	// MaxInFlightPerGrant 是每个 grant 同时进行的请求数上限；0 表示不限。
	MaxInFlightPerGrant int
	// StreamFinalizeDelay 是流式终态之后兜底 Finalize 的延迟（HTTPTransportPostHook 的流式 completer 只在
	// 100ms 槽位内尽力运行，可能被跳过）。
	StreamFinalizeDelay time.Duration
	// StreamFinalizeMaxWait 是兜底定时器为在途 attempt 顺延的上限：超过后照常 Finalize，
	// 未终态的 attempt 按账本规则判定并交给对账，避免某个 attempt 永不终态时定时器无限顺延。
	StreamFinalizeMaxWait time.Duration
	// FinalizeRetryInitial 是 Finalize 失败后退避重试的起始间隔（倍增，上限 FinalizeRetryMax）。
	FinalizeRetryInitial time.Duration
	// FinalizeRetryMax 是退避重试间隔的上限。
	FinalizeRetryMax time.Duration
}

// Plugin 同时实现 schemas.HTTPTransportPlugin 与 schemas.LLMPlugin，以 pre_builtin、order 0 注册。
type Plugin struct {
	d    Deps
	mgr  *Manager
	stop chan struct{}
	// stopOnce 保证 stop 只关闭一次：Cleanup 会被上游和 wrapper 各调用一次，兜底路径下可能同时发生。
	stopOnce sync.Once
	wg       sync.WaitGroup
	// draining 在进程收到关闭信号后置位：新的推理请求以 503 拒绝（KTD23）。
	draining atomic.Bool
}

var (
	_ schemas.HTTPTransportPlugin = (*Plugin)(nil)
	_ schemas.LLMPlugin           = (*Plugin)(nil)
)

// New 创建插件并启动状态清理。
func New(d Deps) *Plugin {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.StreamFinalizeDelay <= 0 {
		d.StreamFinalizeDelay = 250 * time.Millisecond
	}
	if d.StreamFinalizeMaxWait <= 0 {
		d.StreamFinalizeMaxWait = 10 * time.Minute
	}
	if d.FinalizeRetryInitial <= 0 {
		d.FinalizeRetryInitial = time.Second
	}
	if d.FinalizeRetryMax <= 0 {
		d.FinalizeRetryMax = 30 * time.Second
	}
	if d.DefaultStrategy == "" {
		d.DefaultStrategy = router.StrategyStatic
	}
	p := &Plugin{d: d, mgr: NewManager(d.ManagerCapacity, 30*time.Second, d.StreamFinalizeMaxWait+30*time.Second, d.Now), stop: make(chan struct{})}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
				p.mgr.Sweep()
			}
		}
	}()
	return p
}

// SetDraining 进入 draining：之后的新推理请求在 Gate 处以 503 gateway_draining 拒绝，不做任何预留。
func (p *Plugin) SetDraining() { p.draining.Store(true) }

// Drain 按已收集的证据结算所有已准入但尚未结算的请求，不等流式兜底定时器（KTD23）。ctx 到期时剩余的请求留给
// 下次启动的清扫器。返回结算的请求数。
//
// 正常关闭时在 HTTP 服务已经停止（所有请求处理都已结束）之后调用。兜底路径（关闭超时或再次收到信号）会在请求处理
// 还在进行时调用：尚未结束的 attempt 没有终态证据，账本按未知处理；finalize 自身幂等，之后处理函数再触发的结算是空操作。
func (p *Plugin) Drain(ctx context.Context) int {
	ids := p.mgr.Pending()
	n := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		p.finalize(id, "shutdown")
		n++
	}
	return n
}

// Manager 暴露每请求状态（清扫器用它判断请求是否仍在进行）。
func (p *Plugin) Manager() *Manager { return p.mgr }

// GetName 实现 schemas.BasePlugin。
func (p *Plugin) GetName() string { return PluginName }

// Cleanup 实现 schemas.BasePlugin，在 Bifrost 关闭时调用。可以重复调用，也可以并发调用。
func (p *Plugin) Cleanup() error {
	p.stopOnce.Do(func() { close(p.stop) })
	p.wg.Wait()
	return nil
}

// HTTPTransportPreAuthHook 不做事：Gate 需要在鉴权中间件之后运行。
func (p *Plugin) HTTPTransportPreAuthHook(*schemas.BifrostContext, *schemas.HTTPRequest) (*schemas.HTTPResponse, error) {
	return nil, nil
}

// PreRequestHook 不做事：它的错误不能阻断请求，路由与准入已在 Gate 中完成。
func (p *Plugin) PreRequestHook(*schemas.BifrostContext, *schemas.BifrostRequest) error { return nil }

// HTTPTransportStreamChunkHook 原样放行。
func (p *Plugin) HTTPTransportStreamChunkHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	return chunk, nil
}

func (p *Plugin) warn(format string, args ...any) {
	if p.d.Logger != nil {
		p.d.Logger.Warn("[jev-gateway] "+format, args...)
	}
}

func (p *Plugin) errorf(format string, args ...any) {
	if p.d.Logger != nil {
		p.d.Logger.Error("[jev-gateway] "+format, args...)
	}
}

func requestIDFromCtx(ctx *schemas.BifrostContext) string {
	if v, ok := ctx.Value(ctxKeyRequestID).(string); ok && v != "" {
		return v
	}
	if v, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string); ok {
		return v
	}
	return ""
}
