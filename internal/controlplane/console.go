package controlplane

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	"jevrouting/web"
)

// consoleCSP 禁止内联脚本与外部资源（KTD14）；控制台与 Bifrost 控制台同源，XSS 等同 admin 失陷。
const consoleCSP = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
	"object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

var consoleTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
}

func (s *Server) registerConsole() {
	files, err := fs.Sub(web.Console, "console")
	if err != nil {
		panic(err)
	}
	s.mux.HandleFunc("GET /jev/{$}", func(w http.ResponseWriter, r *http.Request) { serveConsoleFile(w, files, "index.html") })
	s.mux.HandleFunc("GET /jev/assets/{path...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("path")
		if name == "" || name == "index.html" || strings.Contains(name, "..") || path.Clean(name) != name {
			http.NotFound(w, r)
			return
		}
		serveConsoleFile(w, files, name)
	})
}

func serveConsoleFile(w http.ResponseWriter, files fs.FS, name string) {
	ctype, ok := consoleTypes[path.Ext(name)]
	data, err := fs.ReadFile(files, name)
	if !ok || err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found\n"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Security-Policy", consoleCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}
