package mockllm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	s := New(Config{})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		s.Close()
		ts.Close()
	})
	return s, ts
}

func chatBody(model, userText string, stream bool, extra map[string]any) []byte {
	body := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": userText}},
	}
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	for k, v := range extra {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	return b
}

func post(t *testing.T, ctx context.Context, url string, body []byte, jevID string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if jevID != "" {
		req.Header.Set(CorrelationHeader, jevID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// readSSE 读取全部 data 帧（不含 "data: " 前缀）。
func readSSE(t *testing.T, r io.Reader) []string {
	t.Helper()
	var frames []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			frames = append(frames, strings.TrimPrefix(line, "data: "))
		}
	}
	return frames
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Role    *string `json:"role"`
			Content *string `json:"content"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

func decodeChunk(t *testing.T, frame string) chunk {
	t.Helper()
	var c chunk
	if err := json.Unmarshal([]byte(frame), &c); err != nil {
		t.Fatalf("frame %q is not JSON: %v", frame, err)
	}
	return c
}

func TestNonStreamReturnsContentAndFormulaUsage(t *testing.T) {
	_, ts := newTestServer(t)
	text := "hello mock" // 10 字节 → ceil(10/4)=3，加每条消息 3
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", text, false, nil), "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Usage.PromptTokens != 6 {
		t.Errorf("prompt_tokens = %d, want 6", out.Usage.PromptTokens)
	}
	if out.Usage.CompletionTokens != 16 || out.Usage.TotalTokens != 22 {
		t.Errorf("usage = %+v, want completion 16 (cheap-mini default), total 22", out.Usage)
	}
	if !strings.HasPrefix(out.Choices[0].Message.Content, "[cheap-mini]") || out.Choices[0].FinishReason != "stop" {
		t.Errorf("choice = %+v", out.Choices[0])
	}
}

func TestStreamEmitsRoleDeltasFinishUsageAndDone(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("std-plus", "hi [[mock:tokens=5]]", true, nil), "")
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	frames := readSSE(t, resp.Body)
	// role + 5 content + finish + usage + [DONE]
	if len(frames) != 9 {
		t.Fatalf("got %d frames: %v", len(frames), frames)
	}
	if c := decodeChunk(t, frames[0]); c.Choices[0].Delta.Role == nil || *c.Choices[0].Delta.Role != "assistant" {
		t.Errorf("first frame is not a role delta: %s", frames[0])
	}
	for i := 1; i <= 5; i++ {
		c := decodeChunk(t, frames[i])
		if c.Choices[0].Delta.Content == nil || *c.Choices[0].Delta.Content == "" {
			t.Errorf("frame %d is not a content delta: %s", i, frames[i])
		}
	}
	if c := decodeChunk(t, frames[6]); c.Choices[0].FinishReason == nil || *c.Choices[0].FinishReason != "stop" {
		t.Errorf("frame 6 is not the finish frame: %s", frames[6])
	}
	c := decodeChunk(t, frames[7])
	if c.Usage == nil || c.Usage.CompletionTokens != 5 || len(c.Choices) != 0 {
		t.Errorf("frame 7 is not the usage frame: %s", frames[7])
	}
	if frames[8] != "[DONE]" {
		t.Errorf("last frame = %q, want [DONE]", frames[8])
	}
}

func TestStatusMarkerFailsBeforeAnySSEBytes(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x [[mock:status=500]]", true, nil), "")
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 500 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if strings.Contains(string(body), "data:") || !strings.Contains(string(body), `"error"`) {
		t.Errorf("body = %s, want a JSON error without SSE frames", body)
	}
}

func TestMidstreamErrorAfterNDeltasWithoutDone(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x [[mock:midstream_error_after=3]]", true, nil), "")
	defer resp.Body.Close()
	frames := readSSE(t, resp.Body)
	// role + 3 content + error
	if len(frames) != 5 {
		t.Fatalf("got %d frames: %v", len(frames), frames)
	}
	if c := decodeChunk(t, frames[4]); c.Error == nil || c.Error.Code != "mock_midstream_error" {
		t.Errorf("last frame is not an error event: %s", frames[4])
	}
	for _, f := range frames {
		if f == "[DONE]" {
			t.Fatal("midstream error must not be followed by [DONE]")
		}
	}
}

func TestNoUsageMarkerOmitsUsageFrame(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x [[mock:no_usage]] [[mock:tokens=2]]", true, nil), "")
	defer resp.Body.Close()
	frames := readSSE(t, resp.Body)
	for _, f := range frames {
		if f != "[DONE]" && decodeChunk(t, f).Usage != nil {
			t.Fatalf("unexpected usage frame: %s", f)
		}
	}
	if frames[len(frames)-1] != "[DONE]" {
		t.Errorf("stream should still end with [DONE]")
	}
}

func TestTTFTMarkerDelaysFirstByte(t *testing.T) {
	_, ts := newTestServer(t)
	start := time.Now()
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x [[mock:ttft_ms=400]]", true, nil), "")
	elapsed := time.Since(start)
	resp.Body.Close()
	if elapsed < 400*time.Millisecond {
		t.Errorf("first byte after %v, want >= 400ms", elapsed)
	}
}

func TestHangUntilClientDisconnectsIsObserved(t *testing.T) {
	s, ts := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := post(t, ctx, ts.URL, chatBody("cheap-mini", "x [[mock:hang]] [[mock:tokens=2]]", true, nil), "req-hang")
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	got := 0
	for got < 3 { // role + 2 content
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			got++
		}
	}
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		recs := s.Requests("req-hang")
		if len(recs) == 1 && recs[0].CancelObserved {
			if recs[0].Outcome != OutcomeCancelled || recs[0].DeltasSent != 2 {
				t.Errorf("record = %+v", recs[0])
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("cancel not observed: %+v", s.Requests("req-hang"))
}

func TestUnknownModelReturns404(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("nope", "x", false, nil), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestTokensMarkerAndMaxTokensControlCompletion(t *testing.T) {
	_, ts := newTestServer(t)
	decode := func(resp *http.Response) (int, string) {
		defer resp.Body.Close()
		var out struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage struct {
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Usage.CompletionTokens, out.Choices[0].FinishReason
	}
	n, fr := decode(post(t, context.Background(), ts.URL, chatBody("strong-pro", "x [[mock:tokens=7]]", false, nil), ""))
	if n != 7 || fr != "stop" {
		t.Errorf("tokens=7: got %d %q", n, fr)
	}
	n, fr = decode(post(t, context.Background(), ts.URL,
		chatBody("strong-pro", "x [[mock:tokens=50]]", false, map[string]any{"max_completion_tokens": 9}), ""))
	if n != 9 || fr != "length" {
		t.Errorf("capped by max_completion_tokens: got %d %q, want 9 length", n, fr)
	}
}

func TestUnknownMarkerIsRejected(t *testing.T) {
	_, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x [[mock:explode]]", false, nil), "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestCorrelationIDRecordsReceivedModelAndCounts(t *testing.T) {
	s, ts := newTestServer(t)
	resp := post(t, context.Background(), ts.URL, chatBody("std-plus", "x", false, nil), "jev-123")
	resp.Body.Close()
	resp = post(t, context.Background(), ts.URL, chatBody("cheap-mini", "x", true, nil), "jev-123")
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs := s.Requests("jev-123")
	if len(recs) != 2 || recs[0].Model != "std-plus" || recs[1].Model != "cheap-mini" {
		t.Fatalf("records = %+v", recs)
	}
	for _, r := range recs {
		if r.CancelObserved || r.Outcome != OutcomeCompleted {
			t.Errorf("record = %+v", r)
		}
	}
	st := s.Snapshot()
	if st.CallsByModel["std-plus"] != 1 || st.CallsByModel["cheap-mini"] != 1 || st.TotalCalls != 2 {
		t.Errorf("stats = %+v", st)
	}

	// HTTP 形式的测试接口返回同样的数据。
	hr, err := http.Get(ts.URL + "/_mock/requests?jev_request_id=jev-123")
	if err != nil {
		t.Fatal(err)
	}
	defer hr.Body.Close()
	var body struct {
		Requests []RequestRecord `json:"requests"`
	}
	if err := json.NewDecoder(hr.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Requests) != 2 {
		t.Errorf("/_mock/requests returned %d records", len(body.Requests))
	}
}

func TestPromptTokensFormula(t *testing.T) {
	req := &ChatRequest{
		Messages: []ChatMessage{
			{Role: "system", Content: json.RawMessage(`"abcd"`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"abcdefgh"},{"type":"image_url","image_url":{"url":"data:x"}}]`)},
		},
		Tools: json.RawMessage(`[{"type":"function"}]`),
	}
	// 文本 4+8 字节，tools 21 字节 → ceil(33/4)=9；2 条消息 → 6；1 张图片 → 765
	if got, want := PromptTokens(req), 9+6+765; got != want {
		t.Errorf("PromptTokens = %d, want %d", got, want)
	}
}

func TestModelScopedMarkerOnlyAffectsThatModel(t *testing.T) {
	_, ts := newTestServer(t)
	body := func(model string) []byte { return chatBody(model, "x [[mock:status=500@std-plus]]", false, nil) }
	resp := post(t, context.Background(), ts.URL, body("std-plus"), "")
	resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Fatalf("std-plus: status %d, want 500", resp.StatusCode)
	}
	resp = post(t, context.Background(), ts.URL, body("cheap-mini"), "")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("cheap-mini must ignore a marker scoped to std-plus: status %d", resp.StatusCode)
	}
}
