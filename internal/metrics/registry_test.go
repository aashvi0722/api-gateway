package metrics

import (
	"net/http/httptest"
	"sync"
	"testing"
)

func scrape(r *Registry) string {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

func TestExposition(t *testing.T) {
	r := &Registry{}
	c := r.NewCounter("c_total", "A counter.", "name")
	c.Inc("b")
	c.Inc("a\"\\\n")
	c.Inc("b")
	h := r.NewHistogram("h_seconds", "A histogram.", []float64{0.1, 1}, "route")
	for _, v := range []float64{0.05, 0.1, 0.5, 7} { // 0.1 belongs in the 0.1 bucket.
		h.Observe(v, "/x")
	}
	r.NewGauge("g", "A gauge.", nil, func(emit func(float64, ...string)) { emit(1.5) })

	want := `# HELP c_total A counter.
# TYPE c_total counter
c_total{name="a\"\\\n"} 1
c_total{name="b"} 2
# HELP h_seconds A histogram.
# TYPE h_seconds histogram
h_seconds_bucket{route="/x",le="0.1"} 2
h_seconds_bucket{route="/x",le="1"} 3
h_seconds_bucket{route="/x",le="+Inf"} 4
h_seconds_sum{route="/x"} 7.65
h_seconds_count{route="/x"} 4
# HELP g A gauge.
# TYPE g gauge
g 1.5
`
	if got := scrape(r); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestConcurrentUseLosesNothing(t *testing.T) {
	r := &Registry{}
	c := r.NewCounter("c", "", "l")
	h := r.NewHistogram("h", "", []float64{1})
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 100 {
				c.Inc("x")
				h.Observe(0.5)
			}
			scrape(r)
		})
	}
	wg.Wait()
	want := "# HELP c \n# TYPE c counter\nc{l=\"x\"} 5000\n# HELP h \n# TYPE h histogram\n" +
		"h_bucket{le=\"1\"} 5000\nh_bucket{le=\"+Inf\"} 5000\nh_sum 2500\nh_count 5000\n"
	if got := scrape(r); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
