package tcpproxy

import (
	"encoding/json"
	"net/http"
	"net/http/pprof"
)

// AdminHandler serves:
//
//	GET /metrics         the Stats snapshot as JSON
//	GET /debug/pprof/... live profiles: CPU, heap, goroutines, mutexes, ...
//
// Serve it on a separate, private address, never on the proxied port.
func (p *Proxy) AdminHandler() http.Handler {
	// Method + path patterns: Go 1.22 ServeMux. A POST to /metrics gets
	// 405 Method Not Allowed automatically.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(p.Stats())
	})
	// Importing net/http/pprof registers these on http.DefaultServeMux as
	// a side effect. We use our own mux, so we register them explicitly:
	// nothing gets exposed by accident on some other server that uses the
	// default mux.
	mux.HandleFunc("GET /debug/pprof/", pprof.Index) // also goroutine, heap, ... by name
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	return mux
}
