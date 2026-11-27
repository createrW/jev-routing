package gateway

import (
	"sync"
	"testing"
)

// TestCleanupIsSafeToCallConcurrently：关闭时 Cleanup 会被调用不止一次（上游关闭 Bifrost 客户端时一次，
// wrapper 收尾时一次），兜底路径下这两次可能同时发生。同时调用不能 panic（重复 close 同一个 channel）。
func TestCleanupIsSafeToCallConcurrently(t *testing.T) {
	for round := 0; round < 300; round++ {
		p := New(Deps{})
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := p.Cleanup(); err != nil {
					t.Errorf("cleanup: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
}
