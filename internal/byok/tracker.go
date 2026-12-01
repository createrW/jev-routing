package byok

import (
	"context"
	"sync"
)

type trackedRequest struct {
	principalID string
	cancel      context.CancelFunc
}

// InFlightTracker 维护全局与每连接的有界并发名额，并登记主动取消句柄。
type InFlightTracker struct {
	mu           sync.Mutex
	maxGlobal    int
	maxPerConn   int
	requests     map[string]trackedRequest
	connInFlight map[string]int
}

// NewInFlightTracker 创建并发追踪器。
func NewInFlightTracker(maxGlobal, maxPerConn int) *InFlightTracker {
	if maxGlobal <= 0 {
		maxGlobal = 128
	}
	if maxPerConn <= 0 {
		maxPerConn = 16
	}
	return &InFlightTracker{
		maxGlobal:    maxGlobal,
		maxPerConn:   maxPerConn,
		requests:     make(map[string]trackedRequest),
		connInFlight: make(map[string]int),
	}
}

// RegisterRequest 占用一个全局在途槽位并登记取消函数。达到全局上限时返回 false。
func (t *InFlightTracker) RegisterRequest(reqID, principalID string, cancel context.CancelFunc) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.requests) >= t.maxGlobal {
		return false
	}
	t.requests[reqID] = trackedRequest{principalID: principalID, cancel: cancel}
	return true
}

// UnregisterRequest 释放全局在途槽位。
func (t *InFlightTracker) UnregisterRequest(reqID string) {
	t.mu.Lock()
	delete(t.requests, reqID)
	t.mu.Unlock()
}

// AcquireConn 占用指定连接的并发名额；达到单连接上限时返回 false。
func (t *InFlightTracker) AcquireConn(connID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.connInFlight[connID] >= t.maxPerConn {
		return false
	}
	t.connInFlight[connID]++
	return true
}

// ReleaseConn 归还指定连接的并发名额。
func (t *InFlightTracker) ReleaseConn(connID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.connInFlight[connID]; cur <= 1 {
		delete(t.connInFlight, connID)
	} else {
		t.connInFlight[connID] = cur - 1
	}
}

// Cancel 仅当 requestID 仍处于在途且属于 principalID 时触发取消；返回是否命中并取消。
func (t *InFlightTracker) Cancel(requestID, principalID string) bool {
	t.mu.Lock()
	tr, ok := t.requests[requestID]
	t.mu.Unlock()
	if !ok || tr.principalID != principalID {
		return false
	}
	if tr.cancel != nil {
		tr.cancel()
	}
	return true
}

// CancelAll 取消所有在途请求（进程关闭排空时使用）。
func (t *InFlightTracker) CancelAll() {
	t.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(t.requests))
	for _, tr := range t.requests {
		if tr.cancel != nil {
			cancels = append(cancels, tr.cancel)
		}
	}
	t.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// ActiveCount 返回当前全局在途请求数。
func (t *InFlightTracker) ActiveCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.requests)
}

// HasRequest 报告指定请求是否仍在 BYOK 网关在途表内（供后台清扫器协同判定）。
func (t *InFlightTracker) HasRequest(requestID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.requests[requestID]
	return ok
}

// ConnCount 返回指定连接当前在途请求数。
func (t *InFlightTracker) ConnCount(connID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connInFlight[connID]
}
