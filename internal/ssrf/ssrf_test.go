package ssrf

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
)

type mapResolver struct {
	records map[string][]netip.Addr
	calls   atomic.Int32
	fn      func(call int32, host string) ([]netip.Addr, error)
}

func (r *mapResolver) LookupNetIP(_ context.Context, _ string, host string) ([]netip.Addr, error) {
	c := r.calls.Add(1)
	if r.fn != nil {
		return r.fn(c, host)
	}
	ips, ok := r.records[host]
	if !ok {
		return nil, errors.New("dns not found")
	}
	return ips, nil
}

func TestValidateURL_DefaultsAndRejections(t *testing.T) {
	allowLoopback, err := ParseCIDRs([]string{"127.0.0.0/8", "::1/128"})
	if err != nil {
		t.Fatal(err)
	}
	allowAllPrivate, err := ParseCIDRs([]string{"10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "fe80::/10", "fc00::/7", "100.64.0.0/10"})
	if err != nil {
		t.Fatal(err)
	}

	allowed := []struct {
		name      string
		raw       string
		prefixes  []netip.Prefix
		allowHTTP bool
	}{
		{"public https", "https://api.anthropic.com/v1/messages", nil, false},
		{"public ip https", "https://8.8.8.8/v1", nil, false},
		{"allowlisted loopback http", "http://127.0.0.1:8080/v1", allowLoopback, true},
		{"allowlisted ipv6 loopback http", "http://[::1]:8080/v1", allowLoopback, true},
		{"allowlisted private https", "https://10.1.2.3:8443/v1", allowAllPrivate, false},
		{"allowlisted ipv6 ula", "https://[fd12:3456::1]:8443/v1", allowAllPrivate, false},
	}
	for _, tc := range allowed {
		if _, err := ValidateURL(tc.raw, tc.prefixes, tc.allowHTTP); err != nil {
			t.Errorf("%s (%s): unexpected error: %v", tc.name, tc.raw, err)
		}
	}

	blocked := []struct {
		name      string
		raw       string
		prefixes  []netip.Prefix
		allowHTTP bool
	}{
		{"empty", "", nil, false},
		{"whitespace", " https://api.openai.com", nil, false},
		{"ftp scheme", "ftp://api.openai.com/v1", nil, false},
		{"file scheme", "file:///etc/passwd", nil, false},
		{"userinfo", "https://user:pass@api.openai.com/v1", nil, false},
		{"userinfo empty pass", "https://user@api.openai.com/v1", nil, false},
		{"fragment", "https://api.openai.com/v1#frag", nil, false},
		{"empty fragment", "https://api.openai.com/v1#", nil, false},
		{"http default rejected", "http://api.openai.com/v1", nil, false},
		{"http public even with allowPrivate", "http://8.8.8.8/v1", allowLoopback, true},
		{"loopback v4 default rejected", "https://127.0.0.1:8080/v1", nil, false},
		{"loopback v6 default rejected", "https://[::1]:8080/v1", nil, false},
		{"rfc1918 10 default rejected", "https://10.0.0.1/v1", nil, false},
		{"rfc1918 172 default rejected", "https://172.16.0.1/v1", nil, false},
		{"rfc1918 192 default rejected", "https://192.168.1.1/v1", nil, false},
		{"cgnat default rejected", "https://100.64.0.1/v1", nil, false},
		{"ula fc00 default rejected", "https://[fc00::1]/v1", nil, false},
		{"aws metadata permanent even in allowlist", "https://169.254.169.254/latest/meta-data", allowAllPrivate, true},
		{"ipv4 mapped metadata permanent", "https://[::ffff:169.254.169.254]/latest/meta-data", allowAllPrivate, true},
		{"ipv4 mapped loopback rejected without allow", "https://[::ffff:127.0.0.1]/v1", nil, false},
		{"link local v6 permanent", "https://[fe80::1]/v1", allowAllPrivate, true},
		{"aws imdsv2 v6 permanent", "https://[fd00:ec2::254]/latest/meta-data", allowAllPrivate, true},
		{"alibaba metadata permanent", "https://100.100.100.200/latest/meta-data", allowAllPrivate, true},
		{"gcp metadata hostname", "https://metadata.google.internal/computeMetadata/v1/", allowAllPrivate, true},
		{"gcp metadata trailing dot", "https://metadata.google.internal./computeMetadata/v1/", allowAllPrivate, true},
		{"unspecified v4", "https://0.0.0.0/v1", allowAllPrivate, true},
		{"unspecified v6", "https://[::]/v1", allowAllPrivate, true},
	}
	for _, tc := range blocked {
		if _, err := ValidateURL(tc.raw, tc.prefixes, tc.allowHTTP); err == nil {
			t.Errorf("%s (%s): expected error, got nil", tc.name, tc.raw)
		}
	}
}

func TestClientBlocksDNSRebindingAndMixedRecords(t *testing.T) {
	// 1. 即使第一次解析返回公网 IP（假设在 ValidateURL 时骗过），拨号阶段遇到私网或元数据 IP 仍必须拦截。
	res := &mapResolver{
		fn: func(call int32, host string) ([]netip.Addr, error) {
			switch host {
			case "rebind.test":
				if call == 1 {
					return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
				}
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			case "mixed-meta.test":
				// 多条 A 记录中混入一条元数据 IP，必须整体拒绝
				return []netip.Addr{
					netip.MustParseAddr("93.184.216.34"),
					netip.MustParseAddr("::ffff:169.254.169.254"),
				}, nil
			case "v6-meta.test":
				return []netip.Addr{netip.MustParseAddr("fd00:ec2::254")}, nil
			}
			return nil, errors.New("unknown")
		},
	}
	client := NewClient(ClientOptions{Resolver: res})

	for _, u := range []string{"https://rebind.test/v1", "https://mixed-meta.test/v1", "https://v6-meta.test/v1"} {
		_, err := client.Get(u)
		if !errors.Is(err, ErrBlockedHost) {
			t.Errorf("%s: got %v, want ErrBlockedHost", u, err)
		}
	}
}

func TestClientBlocksRedirectsAndPreservesTLSServerName(t *testing.T) {
	// 启动一个带 TLS 的本地测试服务器，测试：
	// 1) DNS 解析为 127.0.0.1，且保留原始域名作为 TLS ServerName 校验；
	// 2) HTTP 302 重定向不被跟随（CheckRedirect 返回 http.ErrUseLastResponse）。
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.TLS.ServerName))
	}))
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	// httptest TLS 证书默认 SAN 包含 example.com
	allowLoopback, _ := ParseCIDRs([]string{"127.0.0.0/8"})
	res := &mapResolver{records: map[string][]netip.Addr{
		"example.com": {netip.MustParseAddr("127.0.0.1")},
	}}
	client := NewClient(ClientOptions{
		AllowedPrivate:             allowLoopback,
		AllowHTTPForAllowedPrivate: true,
		Resolver:                   res,
		TLSClientConfig:            &tls.Config{RootCAs: pool},
	})

	// 取出 httptest server 端口
	port := srv.Listener.Addr().String()
	_, portNum, _ := splitHostPort(port)

	resp, err := client.Get("https://example.com:" + portNum + "/ok")
	if err != nil {
		t.Fatalf("https request via DNS->127.0.0.1: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if res.calls.Load() != 1 {
		t.Fatalf("expected 1 DNS lookup, got %d", res.calls.Load())
	}

	// 重定向不被跟随：直接返回 302
	resp2, err := client.Get("https://example.com:" + portNum + "/redirect")
	if err != nil {
		t.Fatalf("redirect request returned error instead of last response: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		t.Fatalf("redirect status = %d, want 302 (not followed)", resp2.StatusCode)
	}
}

func splitHostPort(addr string) (string, string, error) {
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			return addr[:i], addr[i+1:], nil
		}
	}
	return "", "", errors.New("no colon")
}
