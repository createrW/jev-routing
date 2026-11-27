package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/apptest"
	"jevrouting/internal/testutil"
)

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// TestNoRouteBypassesTheLedger 按嵌入的 Bifrost 实际注册的路由表逐一断言（KTD17、U17）：
// 用一个真实签发的 grant Key（同时放进各类 SDK 的凭证头）调用除 POST /v1/chat/completions 以外的每个路由，
// provider（mockllm）一次 chat 调用都收不到，账本里也没有任何预留——没有入口可以绕过 Gate 与 Attempt Guard。
func TestNoRouteBypassesTheLedger(t *testing.T) {
	if testutil.RaceEnabled {
		t.Skip("embedded Bifrost has known upstream data races; integration tests run in the non-race pass")
	}
	env := apptest.Start(t, apptest.Options{})
	api := env.BaseURL + "/jev/api/v1"
	var app, approved, revealed map[string]any
	_, _, data := call(t, "POST", api+"/applications", env.Tokens["alice"], map[string]any{
		"models": []string{"mockllm/cheap-mini", "mockllm/std-plus", "mockllm/strong-pro"}, "budget_micros": 10_000_000,
		"validity_seconds": 3600, "reason": "route enumeration"})
	json.Unmarshal(data, &app)
	_, _, data = call(t, "POST", api+"/applications/"+app["id"].(string)+"/approve", env.Tokens["bob"], map[string]any{})
	json.Unmarshal(data, &approved)
	gid := approved["grant"].(map[string]any)["id"].(string)
	_, _, data = call(t, "POST", api+"/grants/"+gid+"/reveal", env.Tokens["alice"], nil)
	json.Unmarshal(data, &revealed)
	key := revealed["key"].(string)

	routes := env.App.Gateway.Server.Router.List()
	type target struct{ method, path string }
	var targets []target
	for method, paths := range routes {
		for _, p := range paths {
			if method == http.MethodPost && p == "/v1/chat/completions" {
				continue // 唯一合法的推理入口，由其他测试覆盖
			}
			targets = append(targets, target{method, pathParam.ReplaceAllString(p, "x")})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].method+targets[i].path < targets[j].method+targets[j].path })
	if len(targets) < 50 {
		t.Fatalf("expected the full Bifrost route table, got %d routes", len(targets))
	}
	body, _ := json.Marshal(map[string]any{
		"model": "mockllm/cheap-mini", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"input": "hi", "prompt": "hi", "contents": []any{map[string]any{"parts": []any{map[string]any{"text": "hi"}}}},
		"max_tokens": 16, "stream": false,
	})
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 16}}
	// 结束前关闭连接池：并发加上超时与断连会在池里留下预拨号但从未用过的连接，
	// 服务端关闭时要等到期限才放弃它们（见 bifrostboot.Gateway.Shutdown）。
	defer client.CloseIdleConnections()
	jobs := make(chan target)
	var mu sync.Mutex
	statuses := map[int]int{}
	var ok2xx []string
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for tg := range jobs {
				req, _ := http.NewRequest(tg.method, env.BaseURL+tg.path, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+key)
				req.Header.Set("x-api-key", key)
				req.Header.Set("x-goog-api-key", key)
				req.Header.Set("api-key", key)
				resp, err := client.Do(req)
				code := 0
				if err == nil {
					io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
					resp.Body.Close()
					code = resp.StatusCode
				}
				mu.Lock()
				statuses[code]++
				if code/100 == 2 && strings.HasPrefix(tg.path, "/v1/") {
					ok2xx = append(ok2xx, tg.method+" "+tg.path)
				}
				mu.Unlock()
			}
		}()
	}
	for _, tg := range targets {
		jobs <- tg
	}
	close(jobs)
	wg.Wait()
	// 异步任务类入口可能在后台稍后执行：等一会儿再看 provider 是否收到调用。
	time.Sleep(2 * time.Second)

	if snap := env.Mock.Snapshot(); snap.TotalCalls != 0 {
		t.Fatalf("mockllm received %d call(s) through routes other than POST /v1/chat/completions: %v (statuses %v)", snap.TotalCalls, snap.CallsByModel, statuses)
	}
	if recs := env.Mock.Requests(""); len(recs) != 0 {
		t.Fatalf("mockllm recorded %d chat request(s) that bypassed the gateway: %+v", len(recs), recs)
	}
	var reservations int
	env.App.Store.R.QueryRow(`SELECT count(*) FROM reservations`).Scan(&reservations)
	if reservations != 0 {
		t.Fatalf("%d reservation(s) created by non-chat routes", reservations)
	}
	rep, err := env.App.Ledger.Verify(context.Background())
	if err != nil || !rep.OK() {
		t.Fatalf("ledger drift: %v %v", err, rep.Drifts)
	}
	t.Logf("probed %d routes; status histogram %v; 2xx under /v1/: %v", len(targets), statuses, ok2xx)
}
