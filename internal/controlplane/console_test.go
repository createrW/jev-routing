package controlplane

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsoleIsServedWithSecurityHeaders(t *testing.T) {
	srv := New(Deps{})
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	rec := get("/jev/")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("/jev/: %d %v", rec.Code, rec.Header())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "object-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("CSP must not allow inline or eval: %q", csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("headers: %v", rec.Header())
	}
	if !strings.Contains(rec.Body.String(), `<script type="module" src="/jev/assets/app.js"></script>`) {
		t.Fatal("index.html must load app.js as an external module")
	}
	for path, ctype := range map[string]string{
		"/jev/assets/app.js":                  "text/javascript",
		"/jev/assets/views/my-ai.js":          "text/javascript",
		"/jev/assets/styles.css":              "text/css",
		"/jev/assets/views/request-detail.js": "text/javascript",
		"/jev/assets/views/welcome.js":        "text/javascript",
	} {
		if r := get(path); r.Code != 200 || !strings.HasPrefix(r.Header().Get("Content-Type"), ctype) || r.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: %d %v", path, r.Code, r.Header())
		}
	}
	for _, path := range []string{"/jev/assets/tests/format.test.mjs", "/jev/assets/package.json", "/jev/assets/index.html",
		"/jev/assets/../embed.go", "/jev/assets/%2e%2e/embed.go", "/jev/assets/nope.js", "/jev/assets/"} {
		if r := get(path); r.Code == 200 {
			t.Fatalf("%s must not be served (got %d)", path, r.Code)
		}
	}
	if r := get("/jev/api/v1/me"); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API: %d", r.Code)
	}
}
