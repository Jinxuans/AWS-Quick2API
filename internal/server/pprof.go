package server

import (
	"net/http"
	"net/http/pprof"
	"strings"
)

// servePprof serves the Go runtime's profiles at /admin/debug/pprof/: the
// list at the root, CPU samples at profile (?seconds=, default 30), an
// execution trace at trace, and the runtime's named profiles (heap, allocs,
// goroutine, block, mutex, threadcreate).
//
// Importing net/http/pprof also registers these handlers, unauthenticated, on
// http.DefaultServeMux. Nothing in the gateway serves that mux; keep it so.
func servePprof(w http.ResponseWriter, r *http.Request) {
	switch name := strings.TrimPrefix(r.URL.Path, "/admin/debug/pprof/"); name {
	case "":
		// Outside /debug/pprof/ Index always serves the list, whose links are
		// relative and so stay under this prefix.
		pprof.Index(w, r)
	case "cmdline":
		pprof.Cmdline(w, r)
	case "profile":
		pprof.Profile(w, r)
	case "symbol":
		pprof.Symbol(w, r)
	case "trace":
		pprof.Trace(w, r)
	default:
		pprof.Handler(name).ServeHTTP(w, r)
	}
}
