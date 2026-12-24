package metrics

import "runtime"

// Gateway is the set of metrics that the gateway reports.
type Gateway struct {
	Registry
	// Requests is labelled with route, client and status.
	Requests *Counter
	// Duration is labelled with route.
	Duration *Histogram
	// BackendRequests is labelled with route, backend and result.
	BackendRequests *Counter
	// Retries is labelled with route.
	Retries *Counter
}

var durationBounds = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}

func NewGateway() *Gateway {
	g := &Gateway{}
	g.Requests = g.NewCounter("gateway_requests_total",
		"Requests answered, by route, API key name and status.", "route", "client", "status")
	g.Duration = g.NewHistogram("gateway_request_duration_seconds",
		"Time from receiving a request to finishing the response.", durationBounds, "route")
	g.BackendRequests = g.NewCounter("gateway_backend_requests_total",
		"Calls to backends. The result is success, failure or ignored.", "route", "backend", "result")
	g.Retries = g.NewCounter("gateway_retries_total",
		"Requests sent to another backend after a failure.", "route")
	g.NewGauge("go_goroutines", "Goroutines that currently exist.", nil,
		func(emit func(float64, ...string)) { emit(float64(runtime.NumGoroutine())) })
	return g
}

// Bool converts to the 1 or 0 that Prometheus expects.
func Bool(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
