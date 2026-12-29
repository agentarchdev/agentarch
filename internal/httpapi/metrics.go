package httpapi

import (
	"net/http"
	"time"

	"github.com/agentarchdev/agentarch/internal/metrics"
)

// instrument wraps one route handler with a fixed route name. The route name
// is the handler's, never the request path, so the label set stays bounded
// even when clients probe unknown paths.
func instrument(m *metrics.Metrics, route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		m.HTTPRequest(route, r.Method, status, time.Since(start))
	})
}

// statusRecorder remembers the status a handler wrote. Handlers in this
// package always write a problem or a JSON body, so the zero value only means
// the handler returned without calling WriteHeader.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (rec *statusRecorder) WriteHeader(code int) {
	if rec.status == 0 {
		rec.status = code
	}
	rec.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer for
// streaming routes such as the MCP Streamable HTTP handler.
func (rec *statusRecorder) Unwrap() http.ResponseWriter {
	return rec.ResponseWriter
}

func (rec *statusRecorder) Write(body []byte) (int, error) {
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	return rec.ResponseWriter.Write(body)
}
