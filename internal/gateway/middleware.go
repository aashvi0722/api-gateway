package gateway

import (
	"context"
	"crypto/rand"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"time"
)

type infoKey struct{}

func infoFrom(r *http.Request) *requestInfo {
	return r.Context().Value(infoKey{}).(*requestInfo)
}

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// observe identifies each request, then measures and logs it once it is finished.
func (g *Gateway) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &requestInfo{
			id:     r.Header.Get("X-Request-ID"),
			client: g.clients.Resolve(r),
			proto:  g.clients.Proto(r),
			start:  time.Now(),
		}
		if !validRequestID.MatchString(info.id) {
			info.id = rand.Text()
		}
		w.Header().Set("X-Request-ID", info.id)
		rec := &recorder{ResponseWriter: w}

		g.active.Add(1)
		// Deferred, so that aborted requests are counted and logged as well.
		defer func() {
			g.active.Add(-1)
			duration := time.Since(info.start)
			if info.route != "" {
				g.metrics.Requests.Inc(info.route, info.key.Name, strconv.Itoa(rec.status))
				g.metrics.Duration.Observe(duration.Seconds(), info.route)
			}
			// The query string is left out because it can contain secrets.
			g.log.Info("request",
				"request_id", info.id,
				"method", r.Method,
				"path", r.URL.Path,
				"route", info.route,
				"status", rec.status,
				"bytes", rec.bytes,
				"duration_ms", float64(duration.Microseconds())/1000,
				"client_ip", info.client.String(),
				"client", info.key.Name,
				"key_id", info.key.ID,
			)
		}()
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), infoKey{}, info)))
	})
}

// recoverPanics turns a bug in one request into a 500 for that request only.
func (g *Gateway) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if p == http.ErrAbortHandler {
				panic(p) // Deliberate: tells net/http to drop the connection.
			}
			g.log.Error("panic", "request_id", infoFrom(r).id, "panic", p, "stack", string(debug.Stack()))
			if rec, ok := w.(*recorder); ok && rec.status != 0 {
				panic(http.ErrAbortHandler) // Too late to send a clean error.
			}
			writeError(w, r, http.StatusInternalServerError, "internal_error", "Something went wrong.")
		}()
		next.ServeHTTP(w, r)
	})
}

// recorder remembers what was sent to the client.
type recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *recorder) WriteHeader(status int) {
	// 1xx responses are followed by a final one, except 101.
	if r.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController flush and hijack through the recorder.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
