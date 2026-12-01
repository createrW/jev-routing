package mockllm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	var req AnthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "request body is not valid JSON")
		return
	}
	credHash := credentialHashPrefix(r, ProtocolAnthropic)
	rec := s.begin(r.Header.Get(CorrelationHeader), req.Model, req.Stream, true, ProtocolAnthropic, credHash)

	model, ok := s.models[req.Model]
	if !ok {
		writeAnthropicError(w, http.StatusNotFound, "not_found_error", fmt.Sprintf("model: %s", req.Model))
		s.finish(rec, OutcomeModelNotFound, http.StatusNotFound)
		return
	}
	userText := anthropicLastUserText(req.Messages)
	faults, err := parseFaults(userText, req.Model)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		s.finish(rec, OutcomeBadRequest, http.StatusBadRequest)
		return
	}

	prompt := AnthropicPromptTokens(&req)
	s.update(rec, func(r *RequestRecord) { r.PromptTokens = prompt })

	ctx := r.Context()
	if out := s.wait(ctx, s.firstByteDelay(faults)); out != "" {
		s.finish(rec, out, 0)
		return
	}
	if faults.Status != 0 {
		writeAnthropicError(w, faults.Status, anthropicErrorType(faults.Status), fmt.Sprintf("mock error status %d", faults.Status))
		s.finish(rec, OutcomeErrorStatus, faults.Status)
		return
	}

	var taskResp TaskResponse
	var hasTaskResp bool
	if faults.Tokens == nil {
		taskResp, hasTaskResp = s.resolveTaskResponse(TaskRequest{
			Protocol:  ProtocolAnthropic,
			Model:     req.Model,
			Prompt:    userText,
			MaxTokens: req.MaxTokens,
		})
	}
	if hasTaskResp && taskResp.Status >= 400 {
		writeAnthropicError(w, taskResp.Status, anthropicErrorType(taskResp.Status), fmt.Sprintf("mock task status %d", taskResp.Status))
		s.finish(rec, OutcomeErrorStatus, taskResp.Status)
		return
	}

	target := model.DefaultTokens
	if faults.Tokens != nil {
		target = *faults.Tokens
	} else if hasTaskResp && taskResp.CompletionTokens > 0 {
		target = taskResp.CompletionTokens
	}
	stopReason := "end_turn"
	if req.MaxTokens > 0 && target > req.MaxTokens && !hasTaskResp {
		target = req.MaxTokens
		stopReason = "max_tokens"
	}

	id := "msg_mock_" + strconv.FormatInt(rec.Seq, 10)
	if !req.Stream {
		s.serveAnthropicNonStream(w, ctx, rec, &req, faults, id, prompt, target, stopReason, taskResp, hasTaskResp)
		return
	}
	s.serveAnthropicStream(w, ctx, rec, &req, faults, id, prompt, target, stopReason, taskResp, hasTaskResp)
}

func (s *Server) serveAnthropicNonStream(w http.ResponseWriter, ctx context.Context, rec *RequestRecord, req *AnthropicRequest,
	faults Faults, id string, prompt, target int, stopReason string, taskResp TaskResponse, hasTaskResp bool) {
	if faults.Hang {
		s.finish(rec, s.waitForever(ctx), 0)
		return
	}
	if faults.MidstreamErrorAfter >= 0 {
		writeAnthropicError(w, http.StatusInternalServerError, "api_error", "mock error (non-stream request)")
		s.finish(rec, OutcomeErrorStatus, http.StatusInternalServerError)
		return
	}
	var text string
	if hasTaskResp {
		text = taskResp.Content
		if req.MaxTokens > 0 {
			chunks, truncated := splitTokensForStream(text, req.MaxTokens)
			text = strings.Join(chunks, "")
			target = len(chunks)
			if truncated {
				stopReason = "max_tokens"
			}
		}
	} else {
		var b strings.Builder
		for i := 0; i < target; i++ {
			b.WriteString(tokenText(req.Model, i))
		}
		text = b.String()
	}

	resp := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       []any{map[string]any{"type": "text", "text": text}},
		"stop_reason":   stopReason,
		"stop_sequence": nil,
	}
	if !faults.NoUsage {
		resp["usage"] = map[string]int{
			"input_tokens":  prompt,
			"output_tokens": target,
		}
	}
	writeJSON(w, http.StatusOK, resp)
	s.update(rec, func(r *RequestRecord) { r.CompletionTokens = target })
	s.finish(rec, OutcomeCompleted, http.StatusOK)
}

func (s *Server) serveAnthropicStream(w http.ResponseWriter, ctx context.Context, rec *RequestRecord, req *AnthropicRequest,
	faults Faults, id string, prompt, target int, stopReason string, taskResp TaskResponse, hasTaskResp bool) {
	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	sendEvent := func(eventName string, payload any) bool {
		b, _ := json.Marshal(payload)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	cancelled := func() (string, bool) {
		out := s.wait(ctx, 0)
		return out, out != ""
	}
	midstream := func(emitted int) {
		sendEvent("error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": fmt.Sprintf("mock midstream error after %d deltas", emitted),
			},
		})
		s.finish(rec, OutcomeMidstreamError, http.StatusOK)
	}

	msgStart := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       []any{},
		"stop_reason":   nil,
		"stop_sequence": nil,
	}
	if !faults.NoUsage {
		msgStart["usage"] = map[string]int{
			"input_tokens":  prompt,
			"output_tokens": 0,
		}
	}
	if !sendEvent("message_start", map[string]any{"type": "message_start", "message": msgStart}) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	if !sendEvent("content_block_start", map[string]any{
		"type":          "content_block_start",
		"index":         0,
		"content_block": map[string]any{"type": "text", "text": ""},
	}) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	if !sendEvent("ping", map[string]any{"type": "ping"}) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}

	var chunks []string
	if hasTaskResp {
		var truncated bool
		chunks, truncated = splitTokensForStream(taskResp.Content, req.MaxTokens)
		if truncated {
			stopReason = "max_tokens"
		}
		target = len(chunks)
	} else {
		chunks = make([]string, target)
		for i := 0; i < target; i++ {
			chunks[i] = tokenText(req.Model, i)
		}
	}

	emitted := 0
	for emitted < target {
		if faults.MidstreamErrorAfter == emitted {
			midstream(emitted)
			return
		}
		if emitted > 0 && s.streamInterval > 0 {
			if out := s.wait(ctx, s.streamInterval); out != "" {
				s.finish(rec, out, http.StatusOK)
				return
			}
		} else if out, stop := cancelled(); stop {
			s.finish(rec, out, http.StatusOK)
			return
		}
		if !sendEvent("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": chunks[emitted]},
		}) {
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
	if !sendEvent("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	msgDelta := map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
	}
	if !faults.NoUsage {
		msgDelta["usage"] = map[string]int{"output_tokens": emitted}
	}
	if !sendEvent("message_delta", msgDelta) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	if !sendEvent("message_stop", map[string]any{"type": "message_stop"}) {
		s.finish(rec, OutcomeCancelled, http.StatusOK)
		return
	}
	s.update(rec, func(r *RequestRecord) { r.CompletionTokens = emitted })
	s.finish(rec, OutcomeCompleted, http.StatusOK)
}

func anthropicErrorType(status int) string {
	switch {
	case status == 401:
		return "authentication_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 429:
		return "rate_limit_error"
	case status == 529:
		return "overloaded_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, typ, msg string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}
