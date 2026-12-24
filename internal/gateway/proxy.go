package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"

	"github.com/aashvi0722/api-gateway/internal/upstream"
)

// statusClientClosed is the conventional log status for a client that left
// before the response. The client never sees it.
const statusClientClosed = 499

// identityHeaders are ones backends tend to trust. Clients must not be able to
// set them.
var identityHeaders = []string{"X-User-ID", "X-Real-IP", clientHeader}

func newProxy(pool *upstream.Pool, log *slog.Logger) http.Handler {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			info := infoFrom(pr.In)
			removeAPIKey(pr.Out.Header)
			for _, name := range identityHeaders {
				pr.Out.Header.Del(name)
			}
			for name := range pr.Out.Header {
				// Many frameworks read X_User_ID as X-User-ID, which would get
				// around the checks above. nginx drops these as well.
				if strings.Contains(name, "_") {
					delete(pr.Out.Header, name)
				}
			}
			if info.key.Name != "" {
				pr.Out.Header.Set(clientHeader, info.key.Name)
			}
			pr.SetXForwarded()
			pr.Out.Header.Set("X-Forwarded-For", info.client.String())
			pr.Out.Header.Set("X-Forwarded-Proto", info.proto)
			pr.Out.Header.Set("X-Request-ID", info.id)
		},
		Transport: pool, // Also fills in the address of the chosen backend.
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("X-Request-ID") // The gateway has already set its own.
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			status, code, message := classify(err)
			writeError(w, r, status, code, message)
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// classify maps a proxy error to a response that reveals nothing internal.
func classify(err error) (status int, code, message string) {
	var tooLarge *http.MaxBytesError
	var badBody upstream.ClientBodyError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return statusClientClosed, "client_closed", "The client closed the request."
	case errors.Is(err, upstream.ErrUnavailable):
		return http.StatusServiceUnavailable, "backend_unavailable", "The service is temporarily unavailable."
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, "body_too_large", "The request body is too large."
	case errors.As(err, &badBody):
		return http.StatusBadRequest, "invalid_body", "The request body could not be read."
	case errors.As(err, &netErr) && netErr.Timeout():
		return http.StatusGatewayTimeout, "backend_timeout", "The service took too long to respond."
	default:
		return http.StatusBadGateway, "backend_error", "The service could not be reached."
	}
}
