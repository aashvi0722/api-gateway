// Package metrics collects numbers about the gateway and serves them in the
// Prometheus text format.
package metrics

import (
	"bufio"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Registry holds a set of metrics. It is an http.Handler that Prometheus can scrape.
type Registry struct {
	mu      sync.Mutex
	metrics []metric
	before  []func()
}

type metric interface {
	write(w *bufio.Writer)
}

func (r *Registry) add(m metric) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics = append(r.metrics, m)
}

// BeforeScrape registers f to run at the start of every scrape.
func (r *Registry) BeforeScrape(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.before = append(r.before, f)
}

func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	r.mu.Lock()
	metrics, before := slices.Clone(r.metrics), slices.Clone(r.before)
	r.mu.Unlock()
	for _, f := range before {
		f()
	}
	out := bufio.NewWriter(w)
	for _, m := range metrics {
		m.write(out)
	}
	_ = out.Flush() // Fails only if the scraper has gone.
}

// family is what all kinds of metrics have in common.
type family struct {
	name, help, kind string
	labels           []string
}

func (f family) writeHeader(w *bufio.Writer) {
	w.WriteString("# HELP " + f.name + " " + f.help + "\n# TYPE " + f.name + " " + f.kind + "\n")
}

func (f family) writeSample(w *bufio.Writer, suffix, labels string, value float64) {
	w.WriteString(f.name + suffix)
	if labels != "" {
		w.WriteString("{" + labels + "}")
	}
	w.WriteString(" " + formatFloat(value) + "\n")
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// render turns label values into name="value" pairs.
func (f family) render(values []string) string {
	if len(values) != len(f.labels) {
		panic("metrics: " + f.name + " got the wrong number of labels")
	}
	pairs := make([]string, len(values))
	for i, value := range values {
		pairs[i] = f.labels[i] + `="` + labelEscaper.Replace(value) + `"`
	}
	return strings.Join(pairs, ",")
}

func formatFloat(v float64) string {
	if math.IsInf(v, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// series maps label values to one time series each. Callers must only use label
// values from a small fixed set, never ones chosen by clients.
type series[T any] struct {
	family
	create func() *T
	byKey  sync.Map // Joined label values to *entry[T].
}

type entry[T any] struct {
	labels string
	value  *T
}

func (s *series[T]) get(values []string) *T {
	key := strings.Join(values, "\xff")
	if found, ok := s.byKey.Load(key); ok {
		return found.(*entry[T]).value
	}
	created, _ := s.byKey.LoadOrStore(key, &entry[T]{labels: s.render(values), value: s.create()})
	return created.(*entry[T]).value
}

func (s *series[T]) sorted() []*entry[T] {
	var entries []*entry[T]
	s.byKey.Range(func(_, value any) bool {
		entries = append(entries, value.(*entry[T]))
		return true
	})
	slices.SortFunc(entries, func(a, b *entry[T]) int { return strings.Compare(a.labels, b.labels) })
	return entries
}

// number is a float64 that can be added to concurrently.
type number struct {
	bits atomic.Uint64
}

func (n *number) add(v float64) {
	for {
		old := n.bits.Load()
		if n.bits.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

func (n *number) load() float64 { return math.Float64frombits(n.bits.Load()) }

// Counter is a number that only goes up.
type Counter struct {
	series[number]
}

func (r *Registry) NewCounter(name, help string, labels ...string) *Counter {
	c := &Counter{series[number]{
		family: family{name, help, "counter", labels},
		create: func() *number { return new(number) },
	}}
	r.add(c)
	return c
}

// Inc adds one to the series with these label values.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Add adds v, which must not be negative. Adding 0 makes a series visible before
// anything has happened, so that dashboards show 0 instead of nothing.
func (c *Counter) Add(v float64, values ...string) { c.get(values).add(v) }

func (c *Counter) write(w *bufio.Writer) {
	c.writeHeader(w)
	for _, e := range c.sorted() {
		c.writeSample(w, "", e.labels, e.value.load())
	}
}

// Histogram counts observations by size.
type Histogram struct {
	series[buckets]
	bounds []float64
}

type buckets struct {
	counts []atomic.Uint64 // The last one is for values above every bound.
	sum    number
}

func (r *Registry) NewHistogram(name, help string, bounds []float64, labels ...string) *Histogram {
	h := &Histogram{
		series: series[buckets]{
			family: family{name, help, "histogram", labels},
			create: func() *buckets { return &buckets{counts: make([]atomic.Uint64, len(bounds)+1)} },
		},
		bounds: bounds,
	}
	r.add(h)
	return h
}

// Observe records one value in the series with these label values.
func (h *Histogram) Observe(value float64, values ...string) {
	b := h.get(values)
	i, _ := slices.BinarySearch(h.bounds, value)
	b.counts[i].Add(1)
	b.sum.add(value)
}

func (h *Histogram) write(w *bufio.Writer) {
	h.writeHeader(w)
	for _, e := range h.sorted() {
		separator := ""
		if e.labels != "" {
			separator = ","
		}
		var total uint64
		for i := range e.value.counts {
			total += e.value.counts[i].Load()
			bound := math.Inf(1)
			if i < len(h.bounds) {
				bound = h.bounds[i]
			}
			h.writeSample(w, "_bucket", e.labels+separator+`le="`+formatFloat(bound)+`"`, float64(total))
		}
		h.writeSample(w, "_sum", e.labels, e.value.sum.load())
		h.writeSample(w, "_count", e.labels, float64(total))
	}
}

// gauge reads its values at the moment of the scrape.
type gauge struct {
	family
	read func(emit func(value float64, labels ...string))
}

// NewGauge registers a metric whose current values come from read.
func (r *Registry) NewGauge(name, help string, labels []string, read func(emit func(value float64, labels ...string))) {
	r.add(&gauge{family{name, help, "gauge", labels}, read})
}

func (g *gauge) write(w *bufio.Writer) {
	g.writeHeader(w)
	g.read(func(value float64, labels ...string) {
		g.writeSample(w, "", g.render(labels), value)
	})
}
