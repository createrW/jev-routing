package app

import "testing"

// 机器人回连地址必须能连上监听器：具体非回环地址用该地址，通配/回环地址走回环。
func TestLoopbackURLFollowsListenHost(t *testing.T) {
	for host, want := range map[string]string{
		"127.0.0.1": "http://127.0.0.1:8080",
		"localhost": "http://127.0.0.1:8080",
		"::1":       "http://[::1]:8080",
		"0.0.0.0":   "http://127.0.0.1:8080",
		"::":        "http://[::1]:8080",
		"10.0.0.5":  "http://10.0.0.5:8080",
	} {
		a := &App{opts: Options{ListenHost: host, ListenPort: 8080}}
		if got := a.loopbackURL(); got != want {
			t.Errorf("host %q: loopbackURL = %s, want %s", host, got, want)
		}
	}
}
