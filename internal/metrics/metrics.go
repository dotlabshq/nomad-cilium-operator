// Package metrics is a minimal Prometheus text exposition: counters, gauges
// and one histogram type, with optional labels. It exists so the operator has
// no third-party dependencies.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Registry holds the metrics and serves them.
type Registry struct {
	mu      sync.Mutex
	metrics []*metric
}

type metric struct {
	name, help, kind string
	buckets          []float64
	series           map[string]*series // key: rendered label set
}

type series struct {
	value  float64
	counts []uint64 // histogram buckets (cumulative on render)
	sum    float64
	count  uint64
}

// Counter, Gauge and Histogram are handles to one metric family.
type (
	Counter struct {
		m *metric
		r *Registry
	}
	Gauge struct {
		m *metric
		r *Registry
	}
	Histogram struct {
		m *metric
		r *Registry
	}
)

func (r *Registry) add(name, help, kind string, buckets []float64) *metric {
	m := &metric{name: name, help: help, kind: kind, buckets: buckets, series: map[string]*series{}}
	r.mu.Lock()
	r.metrics = append(r.metrics, m)
	r.mu.Unlock()
	return m
}

func (r *Registry) Counter(name, help string) Counter {
	return Counter{r.add(name, help, "counter", nil), r}
}

func (r *Registry) Gauge(name, help string) Gauge {
	return Gauge{r.add(name, help, "gauge", nil), r}
}

func (r *Registry) Histogram(name, help string, buckets []float64) Histogram {
	return Histogram{r.add(name, help, "histogram", buckets), r}
}

// labelKey renders "k1=v1,k2=v2" pairs given as alternating key, value.
func labelKey(kv []string) string {
	if len(kv) == 0 {
		return ""
	}
	parts := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, fmt.Sprintf("%s=%q", kv[i], kv[i+1]))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (m *metric) get(kv []string) *series {
	k := labelKey(kv)
	s, ok := m.series[k]
	if !ok {
		s = &series{counts: make([]uint64, len(m.buckets))}
		m.series[k] = s
	}
	return s
}

// Add increases the counter. kv is alternating label name, label value.
func (c Counter) Add(v float64, kv ...string) {
	c.r.mu.Lock()
	c.m.get(kv).value += v
	c.r.mu.Unlock()
}

// Inc increases the counter by one.
func (c Counter) Inc(kv ...string) { c.Add(1, kv...) }

// Set sets the gauge.
func (g Gauge) Set(v float64, kv ...string) {
	g.r.mu.Lock()
	g.m.get(kv).value = v
	g.r.mu.Unlock()
}

// Observe records one value.
func (h Histogram) Observe(v float64, kv ...string) {
	h.r.mu.Lock()
	s := h.m.get(kv)
	for i, b := range h.m.buckets {
		if v <= b {
			s.counts[i]++
			break
		}
	}
	s.sum += v
	s.count++
	h.r.mu.Unlock()
}

// Write renders all metrics in the Prometheus text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range r.metrics {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", m.name, m.help, m.name, m.kind)
		keys := make([]string, 0, len(m.series))
		for k := range m.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := m.series[k]
			if m.kind != "histogram" {
				fmt.Fprintf(w, "%s%s %g\n", m.name, braces(k), s.value)
				continue
			}
			var cum uint64
			for i, b := range m.buckets {
				cum += s.counts[i]
				fmt.Fprintf(w, "%s_bucket%s %d\n", m.name, braces(join(k, fmt.Sprintf("le=%q", fmt.Sprintf("%g", b)))), cum)
			}
			fmt.Fprintf(w, "%s_bucket%s %d\n", m.name, braces(join(k, `le="+Inf"`)), s.count)
			fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %d\n", m.name, braces(k), s.sum, m.name, braces(k), s.count)
		}
	}
}

// Handler serves the metrics over HTTP.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		r.Write(w)
	})
}

func braces(k string) string {
	if k == "" {
		return ""
	}
	return "{" + k + "}"
}

func join(a, b string) string {
	if a == "" {
		return b
	}
	return a + "," + b
}
