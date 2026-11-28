package ratelimit

import (
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestBurstThenRefill(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	l := New(10, time.Minute, c.now)
	for i := 0; i < 10; i++ {
		if ok, _ := l.Allow("alice"); !ok {
			t.Fatalf("request %d within the burst was refused", i)
		}
	}
	ok, wait := l.Allow("alice")
	if ok || wait < time.Second || wait > 6*time.Second {
		t.Fatalf("11th request: ok=%v wait=%v, want refused with a ~6s wait", ok, wait)
	}
	// 其他人不受影响。
	if ok, _ := l.Allow("bob"); !ok {
		t.Fatal("another key was refused")
	}
	c.add(6 * time.Second)
	if ok, _ := l.Allow("alice"); !ok {
		t.Fatal("a token should have been refilled after 6 seconds")
	}
	if ok, _ := l.Allow("alice"); ok {
		t.Fatal("only one token should have been refilled")
	}
}

func TestIdleBucketsAreCollected(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	l := New(5, time.Minute, c.now)
	for i := 0; i < 100; i++ {
		l.Allow(string(rune('a'+i%26)) + string(rune('A'+i/26)))
	}
	if l.Len() != 100 {
		t.Fatalf("tracked = %d", l.Len())
	}
	c.add(2 * time.Minute)
	l.Allow("fresh")
	if l.Len() != 1 {
		t.Fatalf("idle buckets were not collected: %d tracked", l.Len())
	}
}

func TestConcurrentAllowNeverExceedsTheBurst(t *testing.T) {
	l := New(20, time.Hour, nil)
	var mu sync.Mutex
	allowed := 0
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := l.Allow("alice"); ok {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 20 {
		t.Fatalf("allowed = %d, want 20", allowed)
	}
}
