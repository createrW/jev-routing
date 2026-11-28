package jev

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Guarded 在分类器外层加熔断与并发上限（KTD8，U8 加固）。对路由器只表现为类型化错误：
// 熔断打开时返回 KindCircuitOpen（不发请求），超过并发上限时立即返回 KindRateLimited（不排队等待）。
//
// 熔断：系统性失败（超时、限流、过载、5xx、传输错误、无效响应、鉴权失败）连续达到阈值后打开；
// 冷却期过后进入半开，只放行一次探测，探测成功则关闭，失败则重新打开。请求本身的问题
// （内容不可外发、请求非法、超长等）不计入失败。
type Guarded struct {
	inner     Classifier
	threshold int
	cooldown  time.Duration
	sem       chan struct{}
	now       func() time.Time

	mu        sync.Mutex
	failures  int
	openUntil time.Time
	probing   bool
}

// NewGuarded 包装分类器；now 为 nil 时使用 time.Now。
func NewGuarded(inner Classifier, threshold int, cooldown time.Duration, maxConcurrency int, now func() time.Time) *Guarded {
	if threshold <= 0 {
		threshold = 5
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 32
	}
	if now == nil {
		now = time.Now
	}
	return &Guarded{inner: inner, threshold: threshold, cooldown: cooldown, sem: make(chan struct{}, maxConcurrency), now: now}
}

var breakerFailures = map[ErrorKind]bool{
	KindTimeout: true, KindRateLimited: true, KindOverloaded: true, KindServer: true, KindTransport: true,
	KindInvalidResponse: true, KindAuth: true,
}

// Classify 实现 Classifier。分类器 panic 时转成“服务端错误”并计入熔断：否则半开探测的标记永远不会复位，
// 熔断器会一直拒绝（KTD15）。
func (g *Guarded) Classify(ctx context.Context, in Input) (res *Result, err error) {
	select {
	case g.sem <- struct{}{}:
	default:
		return nil, &Error{Kind: KindRateLimited, Detail: "jev concurrency limit reached"}
	}
	defer func() { <-g.sem }()
	probe, err := g.admit()
	if err != nil {
		return nil, err
	}
	defer func() {
		if p := recover(); p != nil {
			res, err = nil, &Error{Kind: KindServer, Detail: "classifier panicked"}
			g.record(probe, err)
		}
	}()
	res, err = g.inner.Classify(ctx, in)
	// 调用方取消不代表 Jev 故障，不计入熔断失败。
	recorded := err
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		recorded = &Error{Kind: KindBadRequest, Err: err}
	}
	g.record(probe, recorded)
	return res, err
}

func (g *Guarded) admit() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.openUntil.IsZero() {
		return false, nil
	}
	if g.now().Before(g.openUntil) || g.probing {
		return false, &Error{Kind: KindCircuitOpen, Detail: "jev circuit breaker is open"}
	}
	g.probing = true
	return true, nil
}

func (g *Guarded) record(probe bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if probe {
		g.probing = false
	}
	if err == nil || !breakerFailures[KindOf(err)] {
		// 只有真正完成的探测成功才关闭熔断；熔断打开期间到达的在途成功/请求自身错误不得提前关闭，
		// 探测遇到请求自身错误时保持打开，由下一个请求再次探测。
		if err == nil && (probe || g.openUntil.IsZero()) {
			g.failures, g.openUntil = 0, time.Time{}
		}
		return
	}
	g.failures++
	if probe || g.failures >= g.threshold {
		g.openUntil = g.now().Add(g.cooldown)
	}
}

// GuardSnapshot 是熔断与并发的只读快照（开发者看板，KTD11）。
type GuardSnapshot struct {
	State          string `json:"state"`
	Failures       int    `json:"consecutive_failures"`
	Threshold      int    `json:"failure_threshold"`
	InFlight       int    `json:"in_flight"`
	MaxConcurrency int    `json:"max_concurrency"`
}

// Snapshot 返回熔断状态与当前并发。
func (g *Guarded) Snapshot() GuardSnapshot {
	state := g.State()
	g.mu.Lock()
	failures := g.failures
	g.mu.Unlock()
	return GuardSnapshot{State: state, Failures: failures, Threshold: g.threshold, InFlight: len(g.sem), MaxConcurrency: cap(g.sem)}
}

// State 报告熔断状态（closed / open / half_open），供测试与诊断使用。
func (g *Guarded) State() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.openUntil.IsZero():
		return "closed"
	case g.now().Before(g.openUntil) && !g.probing:
		return "open"
	default:
		return "half_open"
	}
}
