package ledger

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestConcurrentAdmissionMatchesDefinition 覆盖 AE5：余量 10W 时 30 个 goroutine 各申请 W，
// 恰好 min(N, ⌊H/W⌋) = 10 个被准入。
func TestConcurrentAdmissionMatchesDefinition(t *testing.T) {
	const w = 700
	f := newFixture(t, 10*w)
	var ok, insufficient, other atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := f.admit(fmt.Sprintf("r-%02d", i), "cheap", cheapCand(w))
			switch {
			case err == nil:
				ok.Add(1)
			case isInsufficient(err):
				insufficient.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 10 || insufficient.Load() != 20 || other.Load() != 0 {
		t.Fatalf("admitted %d, insufficient %d, other %d; want 10/20/0", ok.Load(), insufficient.Load(), other.Load())
	}
	if b := f.balance(); b.HeldMicros != 10*w {
		t.Fatalf("held = %d, want %d", b.HeldMicros, 10*w)
	}
	f.verifyClean()
}

func isInsufficient(err error) bool {
	_, ok := IsBudgetInsufficient(err)
	return ok
}

// TestRevocationIsSerializedWithAdmission：撤销提交之后开始的准入一律失败。
func TestRevocationIsSerializedWithAdmission(t *testing.T) {
	f := newFixture(t, 1_000_000)
	var revokedAt atomic.Int64 // UnixNano，0 表示尚未撤销
	var wg sync.WaitGroup
	var seq atomic.Int64
	stop := make(chan struct{})
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now().UnixNano()
				_, err := f.admit(fmt.Sprintf("r-%d", seq.Add(1)), "cheap", cheapCand(50))
				if rv := revokedAt.Load(); rv != 0 && start > rv && err == nil {
					t.Errorf("admission that started after revocation succeeded")
				}
				if err != nil && !errors.Is(err, ErrKeyRevoked) {
					t.Errorf("unexpected error: %v", err)
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := f.st.W.Exec(`UPDATE grants SET status = 'revoked' WHERE id = 'g-1'`); err != nil {
		t.Fatal(err)
	}
	revokedAt.Store(time.Now().UnixNano())
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	f.verifyClean()
}
