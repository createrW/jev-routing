package jev

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newTestHTTP(t *testing.T, url string, deadline time.Duration) *HTTPClassifier {
	t.Helper()
	c, err := NewHTTP(HTTPConfig{BaseURL: url, APIKey: "test-key", Model: "jev-1.14.0", Deadline: deadline, MaxStateChars: 20, DevMode: true})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRequestMatchesDocumentedShape(t *testing.T) {
	var got struct {
		method, path, auth, ctype string
		body                      []byte
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.auth, got.ctype = r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		got.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(t, "response_ok.json"))
	}))
	defer srv.Close()
	c := newTestHTTP(t, srv.URL, time.Second)
	res, err := c.Classify(context.Background(), Input{LastUserMessage: "请帮我看看这段代码为什么报错，谢谢你的帮助呀"})
	if err != nil {
		t.Fatal(err)
	}
	if got.method != http.MethodPost || got.path != "/v1/systemone" || got.auth != "Bearer test-key" || got.ctype != "application/json" {
		t.Fatalf("request = %s %s auth=%q ctype=%q", got.method, got.path, got.auth, got.ctype)
	}
	var body struct {
		Model     string `json:"model"`
		State     string `json:"state"`
		Questions map[string]struct {
			Type         string          `json:"type"`
			Instructions string          `json:"instructions"`
			Criteria     json.RawMessage `json:"criteria"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Model != "jev-1.14.0" {
		t.Errorf("model = %q, want the pinned version", body.Model)
	}
	if want := []rune("请帮我看看这段代码为什么报错，谢谢你的帮助呀")[:20]; body.State != string(want) {
		t.Errorf("state = %q, want the message truncated to 20 runes", body.State)
	}
	tt := body.Questions[QuestionTaskType]
	if tt.Type != "choice" || tt.Instructions == "" || !strings.HasPrefix(string(tt.Criteria), `{"chitchat":`) {
		t.Errorf("task_type question = %+v (criteria must be an ordered object)", tt)
	}
	var crit map[string]string
	if err := json.Unmarshal(tt.Criteria, &crit); err != nil || len(crit) != 6 {
		t.Errorf("task_type criteria = %s", tt.Criteria)
	}
	cx := body.Questions[QuestionComplexity]
	var levels []string
	if cx.Type != "score" || json.Unmarshal(cx.Criteria, &levels) != nil || len(levels) != MaxComplexity+1 {
		t.Errorf("complexity question = %+v (criteria must be an array of 5 levels)", cx)
	}
	if res.Mode != "real" || res.Model != "jev-1.14.0" || res.TaskType.Choice != "coding" || res.TaskType.Probability() != 0.72 ||
		res.Complexity.Score != 3.19 || res.Usage.InputTokens != 412 || !res.ContentSent || res.CharsSent != 20 {
		t.Errorf("result = %+v", res)
	}
}

func TestDocumentationFixturesParse(t *testing.T) {
	var choice systemOneResponse
	if err := json.Unmarshal(fixture(t, "doc_choice_response.json"), &choice); err != nil {
		t.Fatal(err)
	}
	a := choice.Answers["department"]
	if a.Type != "choice" || *a.Choice != "returns" || *a.Confidence != 1.0 || a.Probabilities["returns"] != 1.0 || choice.Usage.InputTokens != 357 || choice.Model != "jev-1.14.0" {
		t.Errorf("choice fixture = %+v", a)
	}
	var score systemOneResponse
	if err := json.Unmarshal(fixture(t, "doc_score_response.json"), &score); err != nil {
		t.Fatal(err)
	}
	s := score.Answers["severity"]
	if s.Type != "score" || *s.Score != 3.19 || *s.Confidence != 0.34 || s.Probabilities["4"] != 0.59 || len(s.Legend) != 5 || score.Usage.OutputTokens != 17 {
		t.Errorf("score fixture = %+v", s)
	}
}

func TestStatusCodesMapToTypedErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		kind   ErrorKind
	}{
		{400, `{"detail":{"code":"max_tokens_exceeded","message":"too long"}}`, KindContextExceeded},
		{400, `{"detail":"invalid UTF-8"}`, KindBadRequest},
		{401, `{"detail":"bad key"}`, KindAuth},
		{413, `{}`, KindPayloadTooLarge},
		{415, `{}`, KindUnsupportedMedia},
		{422, string(fixture(t, "error_422.json")), KindValidation},
		{429, `{}`, KindRateLimited},
		{529, `{}`, KindOverloaded},
		{500, `{}`, KindServer},
	}
	for _, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		_, err := newTestHTTP(t, srv.URL, time.Second).Classify(context.Background(), Input{LastUserMessage: "hello there"})
		srv.Close()
		if KindOf(err) != c.kind {
			t.Errorf("HTTP %d: kind %q (%v), want %q", c.status, KindOf(err), err, c.kind)
			continue
		}
		if c.status == 422 {
			if !strings.Contains(err.Error(), "body.state:missing") || strings.Contains(err.Error(), "sk-live") {
				t.Errorf("422 error = %q: must summarize loc/type and never echo input", err)
			}
		}
	}
}

func TestDeadlineReturnsTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	start := time.Now()
	_, err := newTestHTTP(t, srv.URL, 100*time.Millisecond).Classify(context.Background(), Input{LastUserMessage: "hello there"})
	elapsed := time.Since(start)
	if KindOf(err) != KindTimeout {
		t.Fatalf("err = %v, want timeout", err)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("timeout after %v, want close to the 100ms deadline", elapsed)
	}
}

func TestInvalidResponsesAreRejected(t *testing.T) {
	bodies := map[string]string{
		"malformed":       `{"model":"jev-1.14.0","answers":`,
		"missing answers": `{"model":"jev-1.14.0","answers":{},"usage":{"input_tokens":1,"output_tokens":1}}`,
		"choice not in criteria": `{"model":"jev-1.14.0","answers":{"task_type":{"type":"choice","choice":"poetry","confidence":0.9,"probabilities":{"poetry":0.9}},
			"complexity":{"type":"score","score":1,"confidence":0.9,"probabilities":{"1":1}}},"usage":{"input_tokens":1,"output_tokens":1}}`,
		"score out of range": `{"model":"jev-1.14.0","answers":{"task_type":{"type":"choice","choice":"coding","confidence":0.9,"probabilities":{"coding":0.9}},
			"complexity":{"type":"score","score":7,"confidence":0.9,"probabilities":{"4":1}}},"usage":{"input_tokens":1,"output_tokens":1}}`,
		"missing usage": `{"model":"jev-1.14.0","answers":{"task_type":{"type":"choice","choice":"coding","confidence":0.9,"probabilities":{"coding":0.9}},
			"complexity":{"type":"score","score":1,"confidence":0.9,"probabilities":{"1":1}}}}`,
	}
	for name, body := range bodies {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		_, err := newTestHTTP(t, srv.URL, time.Second).Classify(context.Background(), Input{LastUserMessage: "hello there"})
		srv.Close()
		if KindOf(err) != KindInvalidResponse {
			t.Errorf("%s: err = %v, want invalid_response", name, err)
		}
	}
}

func TestSensitivePromptIsNeverSent(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := newTestHTTP(t, srv.URL, time.Second)
	for _, in := range []Input{
		{LastUserMessage: "use this key sk-proj-abcdefghijklmnopqrstuvwx to call the API"},
		{LastUserMessage: "describe this picture", HasAttachments: true},
	} {
		if _, err := c.Classify(context.Background(), in); KindOf(err) != KindNotSendable {
			t.Errorf("err = %v, want content_not_sendable", err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d requests for content that must not leave the host", hits.Load())
	}
}

func TestRedirectIsNotFollowedAndBearerDoesNotLeak(t *testing.T) {
	var otherHits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherHits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/v1/systemone", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	_, err := newTestHTTP(t, srv.URL, time.Second).Classify(context.Background(), Input{LastUserMessage: "hello there"})
	if KindOf(err) != KindTransport || otherHits.Load() != 0 {
		t.Fatalf("err = %v, redirect target hits = %d; redirects must not be followed", err, otherHits.Load())
	}
}

func TestEgressRulesOutsideDevMode(t *testing.T) {
	base := HTTPConfig{APIKey: "k", Model: "jev-1.14.0", HostAllowlist: []string{"api.typesafe.ai"}}
	for url, wantOK := range map[string]bool{
		"https://api.typesafe.ai":      true,
		"http://api.typesafe.ai":       false,
		"https://evil.example":         false,
		"https://api.typesafe.ai.evil": false,
	} {
		cfg := base
		cfg.BaseURL = url
		_, err := NewHTTP(cfg)
		if (err == nil) != wantOK {
			t.Errorf("%s: err = %v, want ok=%v", url, err, wantOK)
		}
	}
	dev := base
	dev.BaseURL, dev.DevMode = "http://127.0.0.1:9", true
	if _, err := NewHTTP(dev); err != nil {
		t.Errorf("dev mode should allow a loopback http endpoint: %v", err)
	}
	noKey := base
	noKey.BaseURL, noKey.APIKey = "https://api.typesafe.ai", ""
	if _, err := NewHTTP(noKey); err == nil {
		t.Error("missing API key must be rejected")
	}
}

func TestFailureAfterRequestSentReportsContentSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	_, err := newTestHTTP(t, srv.URL, time.Second).Classify(context.Background(), Input{LastUserMessage: "hello there"})
	var je *Error
	if !errors.As(err, &je) || !je.ContentSent || je.CharsSent != len("hello there") {
		t.Fatalf("a failure after the request went out must carry ContentSent/CharsSent: %#v", err)
	}
	// 请求发出前的失败（不可外发）不应标记为已外发。
	_, err = newTestHTTP(t, srv.URL, time.Second).Classify(context.Background(), Input{LastUserMessage: "sk-" + strings.Repeat("a", 40)})
	if errors.As(err, &je) && je.ContentSent {
		t.Fatalf("not-sendable content must not be marked sent: %v", err)
	}
}
