package media

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Metrics is a dependency-free Prometheus text-format registry covering the
// signals the operations brief asks for: upload success/failure, throughput,
// processing latency, queue depth, and playback token issuance.
type Metrics struct {
	mu         sync.Mutex
	counters   map[string]*atomic.Int64
	histograms map[string]*histogram
	gauges     map[string]func() float64
}

type histogram struct {
	mu      sync.Mutex
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

func NewMetrics() *Metrics {
	return &Metrics{counters: map[string]*atomic.Int64{}, histograms: map[string]*histogram{}, gauges: map[string]func() float64{}}
}

func series(name string, labels ...string) string {
	if len(labels) == 0 {
		return name
	}
	var b strings.Builder
	b.WriteString(name + "{")
	for i := 0; i+1 < len(labels); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%s=%q", labels[i], labels[i+1])
	}
	b.WriteByte('}')
	return b.String()
}

func (m *Metrics) Inc(name string, labels ...string) { m.Add(name, 1, labels...) }

func (m *Metrics) Add(name string, v int64, labels ...string) {
	if m == nil {
		return
	}
	key := series(name, labels...)
	m.mu.Lock()
	c, ok := m.counters[key]
	if !ok {
		c = &atomic.Int64{}
		m.counters[key] = c
	}
	m.mu.Unlock()
	c.Add(v)
}

var defaultBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1800}

func (m *Metrics) Observe(name string, v float64, labels ...string) {
	if m == nil {
		return
	}
	key := series(name, labels...)
	m.mu.Lock()
	h, ok := m.histograms[key]
	if !ok {
		h = &histogram{buckets: defaultBuckets, counts: make([]uint64, len(defaultBuckets))}
		m.histograms[key] = h
	}
	m.mu.Unlock()
	h.mu.Lock()
	for i, b := range h.buckets {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.count++
	h.mu.Unlock()
}

func (m *Metrics) Gauge(name string, fn func() float64) {
	m.mu.Lock()
	m.gauges[name] = fn
	m.mu.Unlock()
}

func (m *Metrics) Render(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.counters))
	for k := range m.counters {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s %d\n", k, m.counters[k].Load())
	}
	hk := make([]string, 0, len(m.histograms))
	for k := range m.histograms {
		hk = append(hk, k)
	}
	sort.Strings(hk)
	for _, k := range hk {
		h := m.histograms[k]
		name, labels := k, ""
		if i := strings.IndexByte(k, '{'); i >= 0 {
			name, labels = k[:i], k[i+1:len(k)-1]+","
		}
		h.mu.Lock()
		for i, b := range h.buckets {
			fmt.Fprintf(w, "%s_bucket{%sle=\"%g\"} %d\n", name, labels, b, h.counts[i])
		}
		fmt.Fprintf(w, "%s_bucket{%sle=\"+Inf\"} %d\n", name, labels, h.count)
		fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %d\n", name, braces(labels), h.sum, name, braces(labels), h.count)
		h.mu.Unlock()
	}
	gk := make([]string, 0, len(m.gauges))
	for k := range m.gauges {
		gk = append(gk, k)
	}
	sort.Strings(gk)
	for _, k := range gk {
		v := m.gauges[k]()
		if !math.IsNaN(v) {
			fmt.Fprintf(w, "%s %g\n", k, v)
		}
	}
}

func braces(labels string) string {
	labels = strings.TrimSuffix(labels, ",")
	if labels == "" {
		return ""
	}
	return "{" + labels + "}"
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		m.Render(w)
	})
}
