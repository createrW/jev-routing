package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"jevrouting/internal/store"
)

func idemRequest() *http.Request {
	return httptest.NewRequest("POST", APIPrefix+"/approval-requests", strings.NewReader(`{}`))
}

func idemState(t *testing.T, c *cp, key string) (state string, rows int) {
	t.Helper()
	c.st.R.QueryRow(`SELECT count(*) FROM idempotency_keys WHERE idem_key = ?`, key).Scan(&rows)
	if rows > 0 {
		c.st.R.QueryRow(`SELECT state FROM idempotency_keys WHERE idem_key = ?`, key).Scan(&state)
	}
	return state, rows
}

// 处理函数 panic 时不能留下 processing 记录，否则同一 key 的重试永远得到 409。
func TestIdempotencyPanicReleasesKey(t *testing.T) {
	c := newCP(t)
	p := store.Principal{ID: "alice"}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic was swallowed; the upstream recovery must still see it")
			}
		}()
		c.srv.idempotent(httptest.NewRecorder(), idemRequest(), p, "panic-key", func(http.ResponseWriter, *http.Request, store.Principal) {
			panic("boom")
		})
	}()
	if _, rows := idemState(t, c, "panic-key"); rows != 0 {
		t.Fatalf("panicking handler left %d idempotency row(s)", rows)
	}
	ran := false
	w := httptest.NewRecorder()
	c.srv.idempotent(w, idemRequest(), p, "panic-key", func(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
		ran = true
		w.WriteHeader(http.StatusCreated)
	})
	if !ran || w.Code != http.StatusCreated {
		t.Fatalf("retry after panic: ran=%v status=%d", ran, w.Code)
	}
	if state, _ := idemState(t, c, "panic-key"); state != "done" {
		t.Fatalf("state after retry = %q, want done", state)
	}
}

// 回写时限从处理函数返回之后才开始计时：处理函数耗时超过时限，响应仍要存下来。
func TestIdempotencyWriteBackAfterSlowHandler(t *testing.T) {
	c := newCP(t)
	old := idempotencyWriteBackTimeout
	idempotencyWriteBackTimeout = 50 * time.Millisecond
	t.Cleanup(func() { idempotencyWriteBackTimeout = old })
	c.srv.idempotent(httptest.NewRecorder(), idemRequest(), store.Principal{ID: "alice"}, "slow-key",
		func(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		})
	if state, _ := idemState(t, c, "slow-key"); state != "done" {
		t.Fatalf("slow handler: idempotency state = %q, want done", state)
	}
}

// 进程在处理中崩溃时记录停在 processing：租约内仍返回 409，租约过后同一 key 可以接管重做。
func TestIdempotencyStaleProcessingIsTakenOver(t *testing.T) {
	c := newCP(t)
	p := store.Principal{ID: "alice"}
	route := "POST " + APIPrefix + "/approval-requests"
	sum := sha256.Sum256([]byte(route + "\n" + `{}`))
	insert := func(key string, ageMillis int64) {
		now := store.Millis(c.srv.d.Now())
		if _, err := c.st.W.Exec(`INSERT INTO idempotency_keys (principal_id, route, idem_key, request_fingerprint, state, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'processing', ?, ?)`, p.ID, route, key, hex.EncodeToString(sum[:]), now-ageMillis, now-ageMillis); err != nil {
			t.Fatal(err)
		}
	}
	handler := func(ran *bool) handlerFunc {
		return func(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
			*ran = true
			w.WriteHeader(http.StatusOK)
		}
	}

	insert("fresh-key", 10_000)
	ran := false
	w := httptest.NewRecorder()
	c.srv.idempotent(w, idemRequest(), p, "fresh-key", handler(&ran))
	if ran || w.Code != http.StatusConflict {
		t.Fatalf("fresh processing row: ran=%v status=%d, want 409 without running", ran, w.Code)
	}

	insert("stale-key", idempotencyLease.Milliseconds()+1_000)
	ran = false
	w = httptest.NewRecorder()
	c.srv.idempotent(w, idemRequest(), p, "stale-key", handler(&ran))
	if !ran || w.Code != http.StatusOK {
		t.Fatalf("stale processing row: ran=%v status=%d, want takeover", ran, w.Code)
	}
	if state, rows := idemState(t, c, "stale-key"); state != "done" || rows != 1 {
		t.Fatalf("after takeover: state=%q rows=%d", state, rows)
	}
}

// 429 与 408 属于临时性限流/超时，不得写入 done 重放；同一 Idempotency-Key 重试应重新执行。
func TestIdempotency429And408AreNotCached(t *testing.T) {
	c := newCP(t)
	p := store.Principal{ID: "alice"}
	for _, transient := range []int{http.StatusTooManyRequests, http.StatusRequestTimeout} {
		key := "transient-" + strings.ReplaceAll(http.StatusText(transient), " ", "-")
		calls := 0
		w1 := httptest.NewRecorder()
		c.srv.idempotent(w1, idemRequest(), p, key, func(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
			calls++
			w.WriteHeader(transient)
			_, _ = w.Write([]byte(`{"error":{"code":"transient"}}`))
		})
		if w1.Code != transient || calls != 1 {
			t.Fatalf("first call status=%d calls=%d", w1.Code, calls)
		}
		if _, rows := idemState(t, c, key); rows != 0 {
			t.Fatalf("transient %d must release idempotency key, got %d rows", transient, rows)
		}
		w2 := httptest.NewRecorder()
		c.srv.idempotent(w2, idemRequest(), p, key, func(w http.ResponseWriter, _ *http.Request, _ store.Principal) {
			calls++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
		if w2.Code != http.StatusCreated || calls != 2 {
			t.Fatalf("retry after %d: status=%d calls=%d", transient, w2.Code, calls)
		}
		if w2.Header().Get("Idempotent-Replayed") != "" {
			t.Fatalf("retry after transient failure must not be marked replayed")
		}
	}
}
