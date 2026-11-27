package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"jevrouting/internal/apptest"
	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
	"jevrouting/internal/testutil"
)

func call(t *testing.T, method, url, token string, body any) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		rd = bytes.NewReader(data)
	}
	req, _ := http.NewRequest(method, url, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}

// TestGracefulShutdownLeavesNoHeldReservations 验证 U19 的关闭顺序：draining 期间新请求 503，
// 关闭后没有残留的冻结预留，store 最后关闭且账本零漂移。
func TestGracefulShutdownLeavesNoHeldReservations(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	env := apptest.Start(t, apptest.Options{})
	api := env.BaseURL + "/jev/api/v1"
	var app, approved, revealed map[string]any
	_, _, data := call(t, "POST", api+"/applications", env.Tokens["alice"], map[string]any{"models": []string{"mockllm/cheap-mini"},
		"budget_micros": 1_000_000, "validity_seconds": 3600, "reason": "lifecycle"})
	json.Unmarshal(data, &app)
	_, _, data = call(t, "POST", api+"/applications/"+app["id"].(string)+"/approve", env.Tokens["bob"], map[string]any{})
	json.Unmarshal(data, &approved)
	gid := approved["grant"].(map[string]any)["id"].(string)
	_, _, data = call(t, "POST", api+"/grants/"+gid+"/reveal", env.Tokens["alice"], nil)
	json.Unmarshal(data, &revealed)
	key := revealed["key"].(string)

	chat := map[string]any{"model": "auto", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "你好"}}}
	if code, _, body := call(t, "POST", env.BaseURL+"/v1/chat/completions", key, chat); code != 200 || !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("stream: %d", code)
	}
	env.App.Plugin.SetDraining()
	code, _, body := call(t, "POST", env.BaseURL+"/v1/chat/completions", key, chat)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "gateway_draining") {
		t.Fatalf("draining: %d %s", code, body)
	}
	env.Stop()

	st, err := store.OpenReadOnly(context.Background(), env.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var held, total int
	st.R.QueryRow(`SELECT count(*) FROM reservations WHERE state = 'held'`).Scan(&held)
	st.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&total)
	if held != 0 || total != 1 {
		t.Fatalf("after shutdown: %d held of %d reservations (the 503 must not reserve)", held, total)
	}
	rep, err := ledger.New(st, nil).Verify(context.Background())
	if err != nil || !rep.OK() {
		t.Fatalf("ledger drift after shutdown: %v %v", err, rep.Drifts)
	}
}
