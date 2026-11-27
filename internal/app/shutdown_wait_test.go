package app

import (
	"errors"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// stopProbe 记录 awaitStop 调用了哪些外部动作。
type stopProbe struct {
	signals, closes atomic.Int32
}

func (p *stopProbe) hooks(backstop time.Duration) stopHooks {
	return stopHooks{
		onSignal:    func(os.Signal) { p.signals.Add(1) },
		closeUnused: func() { p.closes.Add(1) },
		backstop:    backstop,
		poll:        2 * time.Millisecond,
	}
}

func TestAwaitStopReturnsStartupFailureWithoutASignal(t *testing.T) {
	var p stopProbe
	sig, served := make(chan os.Signal, 2), make(chan error, 1)
	boom := errors.New("listen tcp: address already in use")
	served <- boom
	err, forced := awaitStop(sig, served, p.hooks(time.Second))
	if !errors.Is(err, boom) || forced != "" || p.signals.Load() != 0 || p.closes.Load() != 0 {
		t.Fatalf("err=%v forced=%q signals=%d closes=%d", err, forced, p.signals.Load(), p.closes.Load())
	}
}

func TestAwaitStopClosesUnusedConnectionsUntilTheGatewayStops(t *testing.T) {
	var p stopProbe
	sig, served := make(chan os.Signal, 2), make(chan error, 1)
	sig <- syscall.SIGTERM
	go func() {
		// 网关在若干次“断开未使用连接”之后才结束：等待期间必须反复断开，而不是只做一次。
		for p.closes.Load() < 3 {
			time.Sleep(time.Millisecond)
		}
		served <- nil
	}()
	err, forced := awaitStop(sig, served, p.hooks(5*time.Second))
	if err != nil || forced != "" || p.signals.Load() != 1 || p.closes.Load() < 3 {
		t.Fatalf("err=%v forced=%q signals=%d closes=%d", err, forced, p.signals.Load(), p.closes.Load())
	}
}

func TestAwaitStopGivesUpAfterTheBackstop(t *testing.T) {
	var p stopProbe
	sig, served := make(chan os.Signal, 2), make(chan error, 1)
	sig <- syscall.SIGTERM
	start := time.Now()
	err, forced := awaitStop(sig, served, p.hooks(60*time.Millisecond))
	if err != nil || forced == "" || time.Since(start) < 60*time.Millisecond || p.signals.Load() != 1 {
		t.Fatalf("err=%v forced=%q after %s signals=%d", err, forced, time.Since(start), p.signals.Load())
	}
}

func TestAwaitStopSecondSignalStopsWaitingImmediately(t *testing.T) {
	var p stopProbe
	sig, served := make(chan os.Signal, 2), make(chan error, 1)
	sig <- syscall.SIGTERM
	sig <- syscall.SIGINT
	start := time.Now()
	err, forced := awaitStop(sig, served, p.hooks(30*time.Second))
	if err != nil || forced == "" || time.Since(start) > 5*time.Second || p.signals.Load() != 1 {
		t.Fatalf("err=%v forced=%q after %s signals=%d", err, forced, time.Since(start), p.signals.Load())
	}
}
