package jev

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type scripted struct {
	calls atomic.Int32
	mu    sync.Mutex
	errs  []error // 依次返回；用尽后成功
	block chan struct{}
}

func (s *scripted) Classify(context.Context, Input) (*Result, error) {
	s.calls.Add(1)
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return nil, err
	}
	return &Result{}, nil
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func timeoutErr() error { return &Error{Kind: KindTimeout} }

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	inner := &scripted{errs: []error{timeoutErr(), timeoutErr(), nil, timeoutErr(), timeoutErr(), timeoutErr()}}
	g := NewGuarded(inner, 3, 30*time.Second, 4, clock.Now)
	ctx := context.Background()
	for i := 0; i < 6; i++ {
		g.Classify(ctx, Input{})
	}
	if g.State() != "open" || inner.calls.Load() != 6 {
		t.Fatalf("a success must reset the count; 3 consecutive failures open the breaker: state %s calls %d", g.State(), inner.calls.Load())
	}
	_, err := g.Classify(ctx, Input{})
	if KindOf(err) != KindCircuitOpen || inner.calls.Load() != 6 {
		t.Fatalf("open breaker must not call Jev: %v calls %d", err, inner.calls.Load())
	}
	// 冷却后半开：只放行一次探测；探测失败重新打开。
	clock.Add(31 * time.Second)
	inner.mu.Lock()
	inner.errs = []error{timeoutErr()}
	inner.mu.Unlock()
	if _, err := g.Classify(ctx, Input{}); KindOf(err) != KindTimeout || g.State() != "open" {
		t.Fatalf("failed probe must reopen: %v %s", err, g.State())
	}
	clock.Add(31 * time.Second)
	if _, err := g.Classify(ctx, Input{}); err != nil || g.State() != "closed" {
		t.Fatalf("successful probe must close: %v %s", err, g.State())
	}
}

func TestHalfOpenAllowsSingleProbe(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	inner := &scripted{errs: []error{timeoutErr()}}
	g := NewGuarded(inner, 1, time.Second, 4, clock.Now)
	g.Classify(context.Background(), Input{})
	clock.Add(2 * time.Second)
	inner.block = make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := g.Classify(context.Background(), Input{})
		done <- err
	}()
	for inner.calls.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	if _, err := g.Classify(context.Background(), Input{}); KindOf(err) != KindCircuitOpen {
		t.Fatalf("a second call during the probe must be rejected: %v", err)
	}
	close(inner.block)
	if err := <-done; err != nil || g.State() != "closed" {
		t.Fatalf("probe: %v %s", err, g.State())
	}
}

func TestRequestSpecificErrorsDoNotTripTheBreaker(t *testing.T) {
	inner := &scripted{errs: []error{&Error{Kind: KindNotSendable}, &Error{Kind: KindBadRequest}, &Error{Kind: KindContextExceeded}, errors.New("x")}}
	g := NewGuarded(inner, 2, time.Minute, 4, nil)
	for i := 0; i < 4; i++ {
		g.Classify(context.Background(), Input{})
	}
	if g.State() != "closed" {
		t.Fatalf("request-specific errors must not open the breaker: %s", g.State())
	}
}

func TestConcurrencyLimitRejectsImmediately(t *testing.T) {
	inner := &scripted{block: make(chan struct{})}
	g := NewGuarded(inner, 5, time.Minute, 2, nil)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g.Classify(context.Background(), Input{})
		}()
	}
	for inner.calls.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	_, err := g.Classify(context.Background(), Input{})
	if KindOf(err) != KindRateLimited || time.Since(start) > 100*time.Millisecond || inner.calls.Load() != 2 {
		t.Fatalf("over-limit call must fail fast with rate_limited: %v after %v", err, time.Since(start))
	}
	close(inner.block)
	wg.Wait()
	if g.State() != "closed" {
		t.Fatal("rate limiting at our own guard must not count as a Jev failure")
	}
}

func TestHalfOpenProbeWithRequestSpecificErrorKeepsBreakerOpen(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	inner := &scripted{errs: []error{timeoutErr(), &Error{Kind: KindNotSendable}}}
	g := NewGuarded(inner, 1, time.Second, 4, clock.Now)
	g.Classify(context.Background(), Input{})
	clock.Add(2 * time.Second)
	// 探测没有真正访问 Jev（内容不可外发），不得关闭熔断。
	g.Classify(context.Background(), Input{})
	if g.State() == "closed" {
		t.Fatalf("a probe that never reached Jev must not close the breaker: %s", g.State())
	}
}

func TestInFlightSuccessDoesNotCloseOpenBreaker(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	g := NewGuarded(&scripted{}, 1, time.Minute, 4, clock.Now)
	g.mu.Lock()
	g.openUntil = clock.Now().Add(time.Minute)
	g.mu.Unlock()
	// 熔断打开前已在途的请求此刻成功返回（非探测）。
	g.record(false, nil)
	if g.State() != "open" {
		t.Fatalf("in-flight success must not close an open breaker: %s", g.State())
	}
}

func TestCallerCancelDoesNotCountAsFailure(t *testing.T) {
	inner := &scripted{errs: []error{&Error{Kind: KindTransport, Err: context.Canceled}}}
	g := NewGuarded(inner, 1, time.Minute, 4, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.Classify(ctx, Input{})
	if g.State() != "closed" {
		t.Fatalf("caller cancellation must not trip the breaker: %s", g.State())
	}
}

type panicking struct{ calls atomic.Int32 }

func (p *panicking) Classify(context.Context, Input) (*Result, error) {
	p.calls.Add(1)
	panic("boom")
}

// 分类器在半开探测时 panic：转成服务端错误、熔断重新打开，冷却后仍可再次探测（不会卡在“探测中”，KTD15）。
func TestPanicDuringProbeResetsTheBreaker(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	inner := &panicking{}
	g := NewGuarded(inner, 1, time.Second, 4, clock.Now)
	if _, err := g.Classify(context.Background(), Input{}); KindOf(err) != KindServer || g.State() != "open" {
		t.Fatalf("first panic: %v state %s", err, g.State())
	}
	clock.Add(2 * time.Second)
	if _, err := g.Classify(context.Background(), Input{}); KindOf(err) != KindServer {
		t.Fatalf("panicking probe: %v", err)
	}
	if s := g.Snapshot(); s.InFlight != 0 || s.State != "open" || s.Failures != 2 {
		t.Fatalf("snapshot after a panicking probe = %+v", s)
	}
	clock.Add(2 * time.Second)
	if _, err := g.Classify(context.Background(), Input{}); KindOf(err) == KindCircuitOpen {
		t.Fatal("the breaker must allow another probe after the cooldown")
	}
	if inner.calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", inner.calls.Load())
	}
}
