package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"time"

	"jevrouting/internal/store"
)

// 通用幂等存储（U13 加固，KTD11）：写操作可带 Idempotency-Key，按 principal + 路由 + key 存储请求指纹与响应。
//   - 同一 key、相同请求：重放已存的响应（带 Idempotent-Replayed: true），不再执行；
//   - 同一 key、不同请求：422 idempotency_key_reused；
//   - 同一 key 的请求仍在处理：409 idempotency_in_progress；
//   - 5xx 与处理函数 panic 不保存，允许用同一 key 重试；
//   - 处理中的记录超过 idempotencyLease 仍未回写（进程崩溃或回写失败），视为中断，同一 key 可以接管重做。
//     除创建申请外，控制面的写操作本身都有状态检查，重做不会产生第二次效果；创建申请在崩溃窗口内重做可能多出一条待审批申请。
//
// 领取 Key 的路由不进入幂等存储（响应含明文，KTD12）。
const maxIdempotencyKeyLen = 128

// idempotencyLease 远大于控制面处理函数的耗时（短事务加一次本机 admin REST 调用）。
const idempotencyLease = 2 * time.Minute

// idempotencyWriteBackTimeout 是处理函数返回后回写或释放幂等记录的时限（测试中会调小）。
var idempotencyWriteBackTimeout = 5 * time.Second

func validIdempotencyKey(k string) bool {
	if k == "" || len(k) > maxIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }
func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (s *Server) idempotent(w http.ResponseWriter, r *http.Request, p store.Principal, key string, h handlerFunc) {
	if !validIdempotencyKey(key) {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "Idempotency-Key must be 1-%d printable ASCII characters", maxIdempotencyKeyLen))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBodyBytes))
	if err != nil {
		s.fail(w, r, errf(http.StatusBadRequest, "invalid_request", "request body too large or unreadable"))
		return
	}
	route := r.Method + " " + r.URL.Path
	sum := sha256.Sum256(append([]byte(route+"\n"), body...))
	fingerprint := hex.EncodeToString(sum[:])
	ctx := r.Context()

	var replayStatus int
	var replayBody []byte
	err = s.d.Store.WriteTx(ctx, func(tx *sql.Tx) error {
		var fp, state string
		var status sql.NullInt64
		var stored []byte
		var updated int64
		err := tx.QueryRowContext(ctx, `SELECT request_fingerprint, state, response_status, response_body, updated_at FROM idempotency_keys
			WHERE principal_id = ? AND route = ? AND idem_key = ?`, p.ID, route, key).Scan(&fp, &state, &status, &stored, &updated)
		now := store.Millis(s.d.Now())
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err := tx.ExecContext(ctx, `INSERT INTO idempotency_keys (principal_id, route, idem_key, request_fingerprint, state, created_at, updated_at)
				VALUES (?, ?, ?, ?, 'processing', ?, ?)`, p.ID, route, key, fingerprint, now, now)
			return err
		case err != nil:
			return err
		case fp != fingerprint:
			return errf(http.StatusUnprocessableEntity, "idempotency_key_reused", "this Idempotency-Key was used with a different request")
		case state != "done" && now-updated < idempotencyLease.Milliseconds():
			return errf(http.StatusConflict, "idempotency_in_progress", "a request with this Idempotency-Key is still being processed")
		case state != "done":
			// 租约已过：上一次处理没有回写，接管后重做。
			_, err := tx.ExecContext(ctx, `UPDATE idempotency_keys SET updated_at = ? WHERE principal_id = ? AND route = ? AND idem_key = ? AND state = 'processing'`,
				now, p.ID, route, key)
			return err
		}
		replayStatus, replayBody = int(status.Int64), stored
		return nil
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if replayStatus != 0 {
		setCommonHeaders(w)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Idempotent-Replayed", "true")
		w.WriteHeader(replayStatus)
		_, _ = w.Write(replayBody)
		return
	}

	rec := &recorder{header: http.Header{}}
	r.Body = io.NopCloser(bytes.NewReader(body))
	// 客户端断连会取消请求 ctx；回写必须脱离它，否则 key 永久停在 processing。
	// 超时在处理函数返回之后才开始计时，处理函数再慢也不会挤占回写时间。
	writeBack := func(query string, args ...any) error {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idempotencyWriteBackTimeout)
		defer cancel()
		_, err := s.d.Store.W.ExecContext(wctx, query, args...)
		return err
	}
	release := func() {
		_ = writeBack(`DELETE FROM idempotency_keys WHERE principal_id = ? AND route = ? AND idem_key = ? AND state = 'processing'`,
			p.ID, route, key)
	}
	func() {
		defer func() {
			if v := recover(); v != nil {
				release()
				panic(v)
			}
		}()
		h(rec, r, p)
	}()
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	// 5xx、429（限流）与 408（超时）均为临时性失败：释放幂等记录，允许客户端携带原 key 安全重试。
	if rec.status >= 500 || rec.status == http.StatusTooManyRequests || rec.status == http.StatusRequestTimeout {
		release()
	} else if err := writeBack(`UPDATE idempotency_keys SET state = 'done', response_status = ?, response_body = ?, updated_at = ?
		WHERE principal_id = ? AND route = ? AND idem_key = ?`, rec.status, rec.body.Bytes(), store.Millis(s.d.Now()), p.ID, route, key); err != nil {
		s.warn("store idempotent response for %s: %v", route, err)
	}
	for k, vs := range rec.header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(rec.status)
	_, _ = w.Write(rec.body.Bytes())
}
