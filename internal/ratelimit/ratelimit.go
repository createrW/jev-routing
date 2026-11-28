// Package ratelimit 提供按键（通常是人员 id）的令牌桶限频（计划 003 的 KTD6、KTD12）。
//
// 只在单个进程内生效（本系统是单实例，见 store 的实例锁）；空闲足够久的桶会被回收，内存随活跃键数而不是历史键数增长。
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// Limiter 是按键的令牌桶：每个键最多攒 Burst 个令牌，每 Per 时间补充 Burst 个（匀速）。
type Limiter struct {
	mu      sync.Mutex
	burst   float64
	rate    float64 // 每秒补充的令牌数
	now     func() time.Time
	buckets map[string]*bucket
	lastGC  time.Time
}

type bucket struct {
	tokens float64
	at     time.Time
}

// New 创建限频器：每个键在 per 时间内最多 burst 次（突发上限也是 burst）。now 为 nil 时用 time.Now。
func New(burst int, per time.Duration, now func() time.Time) *Limiter {
	if burst < 1 {
		burst = 1
	}
	if per <= 0 {
		per = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &Limiter{burst: float64(burst), rate: float64(burst) / per.Seconds(), now: now, buckets: map[string]*bucket{}}
}

// Allow 为 key 取一个令牌。不允许时返回需要等待的时长（向上取整到秒，至少 1 秒），供 Retry-After 使用。
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.gc(now)
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.at).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.at = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration(math.Ceil((1-b.tokens)/l.rate)) * time.Second
	return false, max(wait, time.Second)
}

// gc 回收已经补满的桶（等价于从未出现过），每分钟最多做一次（调用方持有锁）。
func (l *Limiter) gc(now time.Time) {
	if now.Sub(l.lastGC) < time.Minute {
		return
	}
	l.lastGC = now
	full := time.Duration(l.burst / l.rate * float64(time.Second))
	for k, b := range l.buckets {
		if now.Sub(b.at) >= full {
			delete(l.buckets, k)
		}
	}
}

// Len 返回当前跟踪的键数（测试用）。
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}
