// Package mockllm 实现确定性的 OpenAI 兼容 mock provider（KTD10）。
//
// 它以 Bifrost custom provider（base_provider_type: openai）的身份接入，
// 走真实的 provider 适配路径；故障通过最后一条 user 消息中的 [[mock:...]] 标记注入，
// 每个请求的实际模型与取消情况可经 /_mock/* 测试接口读取。
package mockllm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CorrelationHeader 是 Gate 经 Bifrost 额外请求头转发的关联 id。
const CorrelationHeader = "x-jev-request-id"

const maxBodyBytes = 16 << 20

// Model 是 mockllm 提供的模型。
type Model struct {
	ID string
	// DefaultTokens 是未指定 [[mock:tokens=N]] 时生成的 completion token 数。
	DefaultTokens int
}

// DefaultModels 与 config/models.yaml 中的 mockllm 条目一一对应。
var DefaultModels = []Model{
	{ID: "cheap-mini", DefaultTokens: 16},
	{ID: "std-plus", DefaultTokens: 24},
	{ID: "strong-pro", DefaultTokens: 32},
}

// Config 配置 Server。
type Config struct {
	Models     []Model
	MaxRecords int
	Now        func() time.Time
}

// RequestRecord 是一次 chat completions 调用的观察记录（不含 prompt 或输出原文）。
type RequestRecord struct {
	Seq              int64      `json:"seq"`
	JevRequestID     string     `json:"jev_request_id,omitempty"`
	Model            string     `json:"model"`
	Stream           bool       `json:"stream"`
	IncludeUsage     bool       `json:"include_usage"`
	Status           int        `json:"status"`
	PromptTokens     int        `json:"prompt_tokens"`
	CompletionTokens int        `json:"completion_tokens"`
	DeltasSent       int        `json:"deltas_sent"`
	Outcome          string     `json:"outcome"`
	CancelObserved   bool       `json:"cancel_observed"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

// 调用结果。
const (
	OutcomeInFlight       = "in_flight"
	OutcomeCompleted      = "completed"
	OutcomeErrorStatus    = "error_status"
	OutcomeMidstreamError = "midstream_error"
	OutcomeCancelled      = "cancelled"
	OutcomeServerClosed   = "server_closed"
	OutcomeBadRequest     = "bad_request"
	OutcomeModelNotFound  = "model_not_found"
)

// Server 是 mockllm 的 HTTP 服务。
type Server struct {
	models     map[string]Model
	modelOrder []string
	maxRecords int
	now        func() time.Time

	mu      sync.Mutex
	seq     int64
	calls   map[string]int64
	records []*RequestRecord

	done      chan struct{}
	closeOnce sync.Once
}

// New 创建 Server。
func New(cfg Config) *Server {
	models := cfg.Models
	if len(models) == 0 {
		models = DefaultModels
	}
	s := &Server{
		models:     make(map[string]Model, len(models)),
		maxRecords: cfg.MaxRecords,
		now:        cfg.Now,
		calls:      map[string]int64{},
		done:       make(chan struct{}),
	}
	if s.maxRecords <= 0 {
		s.maxRecords = 10000
	}
	if s.now == nil {
		s.now = time.Now
	}
	for _, m := range models {
		s.models[m.ID] = m
		s.modelOrder = append(s.modelOrder, m.ID)
	}
	return s
}

// Close 释放所有挂起中的请求；之后服务仍可处理新请求。
func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.done) })
}

// Handler 返回路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /_mock/stats", s.handleStats)
	mux.HandleFunc("GET /_mock/requests", s.handleRequests)
	mux.HandleFunc("POST /_mock/reset", s.handleReset)
	return mux
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list"}
	for _, id := range s.modelOrder {
		out.Data = append(out.Data, model{ID: id, Object: "model", OwnedBy: "mockllm"})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) begin(jevID, model string, stream, includeUsage bool) *RequestRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.calls[model]++
	rec := &RequestRecord{
		Seq:          s.seq,
		JevRequestID: jevID,
		Model:        model,
		Stream:       stream,
		IncludeUsage: includeUsage,
		Outcome:      OutcomeInFlight,
		StartedAt:    s.now().UTC(),
	}
	s.records = append(s.records, rec)
	if len(s.records) > s.maxRecords {
		s.records = s.records[len(s.records)-s.maxRecords:]
	}
	return rec
}

func (s *Server) update(rec *RequestRecord, fn func(*RequestRecord)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(rec)
}

func (s *Server) finish(rec *RequestRecord, outcome string, status int) {
	s.update(rec, func(r *RequestRecord) {
		r.Outcome = outcome
		r.Status = status
		if outcome == OutcomeCancelled {
			r.CancelObserved = true
		}
		t := s.now().UTC()
		r.FinishedAt = &t
	})
}

// wait 阻塞 d；客户端断开或服务关闭时提前返回对应结果，正常到期返回空串。
func (s *Server) wait(ctx context.Context, d time.Duration) string {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return OutcomeCancelled
		case <-s.done:
			return OutcomeServerClosed
		default:
			return ""
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return OutcomeCancelled
	case <-s.done:
		return OutcomeServerClosed
	case <-t.C:
		return ""
	}
}

// waitForever 阻塞到客户端断开或服务关闭。
func (s *Server) waitForever(ctx context.Context) string {
	select {
	case <-ctx.Done():
		return OutcomeCancelled
	case <-s.done:
		return OutcomeServerClosed
	}
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "cannot read request body")
		return
	}
	var req ChatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "request body is not valid JSON")
		return
	}
	includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	rec := s.begin(r.Header.Get(CorrelationHeader), req.Model, req.Stream, includeUsage)

	model, ok := s.models[req.Model]
	if !ok {
		writeError(w, http.StatusNotFound, "invalid_request_error", "model_not_found",
			fmt.Sprintf("The model `%s` does not exist", req.Model))
		s.finish(rec, OutcomeModelNotFound, http.StatusNotFound)
		return
	}
	faults, err := parseFaults(lastUserText(req.Messages), req.Model)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_mock_marker", err.Error())
		s.finish(rec, OutcomeBadRequest, http.StatusBadRequest)
		return
	}

	prompt := PromptTokens(&req)
	target := model.DefaultTokens
	if faults.Tokens != nil {
		target = *faults.Tokens
	}
	finishReason := "stop"
	if limit, ok := outputLimit(&req); ok && target > limit {
		target = limit
		finishReason = "length"
	}
	s.update(rec, func(r *RequestRecord) { r.PromptTokens = prompt })

	ctx := r.Context()
	if out := s.wait(ctx, faults.TTFT); out != "" {
		s.finish(rec, out, 0)
		return
	}
	if faults.Status != 0 {
		writeError(w, faults.Status, errorType(faults.Status), "mock_status", fmt.Sprintf("mock error status %d", faults.Status))
		s.finish(rec, OutcomeErrorStatus, faults.Status)
		return
	}

	id := "chatcmpl-mock-" + strconv.FormatInt(rec.Seq, 10)
	created := s.now().Unix()
	if !req.Stream {
		s.serveNonStream(w, ctx, rec, &req, faults, id, created, prompt, target, finishReason)
		return
	}
	s.serveStream(w, ctx, rec, &req, faults, id, created, prompt, target, finishReason, includeUsage)
}

func (s *Server) serveNonStream(w http.ResponseWriter, ctx context.Context, rec *RequestRecord, req *ChatRequest,
	faults Faults, id string, created int64, prompt, target int, finishReason string) {
	if faults.Hang {
		s.finish(rec, s.waitForever(ctx), 0)
		return
	}
	if faults.MidstreamErrorAfter >= 0 {
		// 非流式无法“中途”出错，按 provider 500 处理（docs/dev/mockllm.md）。
		writeError(w, http.StatusInternalServerError, "server_error", "mock_midstream_error", "mock error (non-stream request)")
		s.finish(rec, OutcomeErrorStatus, http.StatusInternalServerError)
		return
	}
	var content strings.Builder
	for i := 0; i < target; i++ {
		content.WriteString(tokenText(req.Model, i))
	}
	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   req.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": content.String()},
			"finish_reason": finishReason,
		}},
	}
	if !faults.NoUsage {
		resp["usage"] = usageObject(prompt, target)
	}
	writeJSON(w, http.StatusOK, resp)
	s.update(rec, func(r *RequestRecord) { r.CompletionTokens = target })
	s.finish(rec, OutcomeCompleted, http.StatusOK)
}

func (s *Server) serveStream(w http.ResponseWriter, ctx context.Context, rec *RequestRecord, req *ChatRequest,
	faults Faults, id string, created int64, prompt, target int, finishReason string, includeUsage bool) {
	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	send := func(v any) bool {
		b, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	cancelled := func() (string, bool) {
		out := s.wait(ctx, 0)
		return out, out != ""
	}
	midstream := func(emitted int) {
		send(map[string]any{"error": map[string]any{
			"message": fmt.Sprintf("mock midstream error after %d deltas", emitted),
			"type":    "server_error",
			"code":    "mock_midstream_error",
		}})
		s.finish(rec, OutcomeMidstreamError, http.StatusOK)
	}

	if !send(chunk(map[string]any{"role": "assistant", "content": ""}, nil)) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	emitted := 0
	for emitted < target {
		if faults.MidstreamErrorAfter == emitted {
			midstream(emitted)
			return
		}
		if out, stop := cancelled(); stop {
			s.finish(rec, out, http.StatusOK)
			return
		}
		if !send(chunk(map[string]any{"content": tokenText(req.Model, emitted)}, nil)) {
			s.finish(rec, OutcomeCancelled, http.StatusOK)
			return
		}
		emitted++
		s.update(rec, func(r *RequestRecord) { r.DeltasSent = emitted })
	}
	if faults.MidstreamErrorAfter >= 0 {
		midstream(emitted)
		return
	}
	if faults.Hang {
		s.finish(rec, s.waitForever(ctx), http.StatusOK)
		return
	}
	if !send(chunk(map[string]any{}, finishReason)) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	if includeUsage && !faults.NoUsage {
		usageChunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   req.Model,
			"choices": []any{},
			"usage":   usageObject(prompt, emitted),
		}
		if !send(usageChunk) {
			s.finish(rec, OutcomeCancelled, http.StatusOK)
			return
		}
	}
	if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
	s.update(rec, func(r *RequestRecord) { r.CompletionTokens = emitted })
	s.finish(rec, OutcomeCompleted, http.StatusOK)
}

// outputLimit 返回请求中 max_tokens 与 max_completion_tokens 的较小者。
func outputLimit(req *ChatRequest) (int, bool) {
	limit, ok := 0, false
	for _, v := range []*int{req.MaxTokens, req.MaxCompletionTokens} {
		if v != nil && *v >= 0 && (!ok || *v < limit) {
			limit, ok = *v, true
		}
	}
	return limit, ok
}

// tokenText 生成第 i 个 token 的文本；首个 token 标明实际服务的模型。
func tokenText(model string, i int) string {
	if i == 0 {
		return "[" + model + "]"
	}
	return " w" + strconv.Itoa(i)
}

func usageObject(prompt, completion int) map[string]int {
	return map[string]int{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      prompt + completion,
	}
}

func errorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

func writeError(w http.ResponseWriter, status int, typ, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": code}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Stats 是 /_mock/stats 的响应。
type Stats struct {
	CallsByModel map[string]int64 `json:"calls_by_model"`
	TotalCalls   int64            `json:"total_calls"`
}

// Snapshot 返回调用统计。
func (s *Server) Snapshot() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{CallsByModel: make(map[string]int64, len(s.calls))}
	for k, v := range s.calls {
		st.CallsByModel[k] = v
		st.TotalCalls += v
	}
	return st
}

// Requests 返回记录副本，jevID 非空时只返回该关联 id 的记录（按 seq 升序）。
func (s *Server) Requests(jevID string) []RequestRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []RequestRecord{}
	for _, r := range s.records {
		if jevID == "" || r.JevRequestID == jevID {
			cp := *r
			if r.FinishedAt != nil {
				t := *r.FinishedAt
				cp.FinishedAt = &t
			}
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// Reset 清空统计与记录。
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = map[string]int64{}
	s.records = nil
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.Snapshot())
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"requests": s.Requests(r.URL.Query().Get("jev_request_id"))})
}

func (s *Server) handleReset(w http.ResponseWriter, _ *http.Request) {
	s.Reset()
	w.WriteHeader(http.StatusNoContent)
}
