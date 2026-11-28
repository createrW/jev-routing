package app

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// waitDefaultKey 等机器人为 token 对应的人签发好默认 Key（启动时自动开通，计划 003 的 KTD5），再查看它，
// 返回 grant id 与 Key 明文。与 apptest.DefaultKey 相同；包内测试不能引用 apptest（apptest 依赖本包）。
func waitDefaultKey(t testing.TB, baseURL, token string) (string, string) {
	t.Helper()
	call := func(method, path string) (int, map[string]any) {
		req, _ := http.NewRequest(method, baseURL+"/jev/api/v1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, out := call("GET", "/me/keys")
		if code != 200 {
			t.Fatalf("GET /me/keys: %d %v", code, out)
		}
		items, _ := out["items"].([]any)
		for _, it := range items {
			k := it.(map[string]any)
			if k["kind"] == "default" && k["status"] == "active" {
				gid := k["id"].(string)
				code, revealed := call("POST", "/grants/"+gid+"/reveal")
				key, _ := revealed["key"].(string)
				if code != 200 || key == "" {
					t.Fatalf("reveal %s: %d %v", gid, code, revealed)
				}
				return gid, key
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no active default key after 30s: %v", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
