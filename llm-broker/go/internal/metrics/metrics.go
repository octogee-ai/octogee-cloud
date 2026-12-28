package metrics

import (
	"bytes"
	"fmt"
	"net/http"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type MetricType string

const (
	TypeCounter   MetricType = "counter"
	TypeGauge     MetricType = "gauge"
	TypeHistogram MetricType = "histogram"
)

type sample struct {
	labels map[string]string
	value  float64
}

type histSample struct {
	labels map[string]string
	counts []uint64
	sum    float64
	total  uint64
}

type CounterVec struct {
	mu      sync.Mutex
	name    string
	help    string
	labels  []string
	samples map[string]*sample
}

type GaugeVec struct {
	mu      sync.Mutex
	name    string
	help    string
	labels  []string
	samples map[string]*sample
}

type HistogramVec struct {
	mu      sync.Mutex
	name    string
	help    string
	labels  []string
	buckets []float64
	samples map[string]*histSample
}

type Registry struct {
	mu         sync.RWMutex
	counters   []*CounterVec
	gauges     []*GaugeVec
	histograms []*HistogramVec
}

func NewRegistry() *Registry {
	return &Registry{}
}

func labelKey(labelNames []string, values map[string]string) string {
	var b strings.Builder
	for i, name := range labelNames {
		if i > 0 {
			b.WriteByte('\x00')
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(values[name])
	}
	return b.String()
}

func cloneLabels(labelNames []string, values map[string]string) map[string]string {
	out := make(map[string]string, len(labelNames))
	for _, name := range labelNames {
		out[name] = values[name]
	}
	return out
}

func escapeLabelValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

func formatLabels(labelNames []string, values map[string]string, extraName, extraVal string) string {
	if len(labelNames) == 0 && extraName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for _, name := range labelNames {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(values[name]))
		b.WriteByte('"')
	}
	if extraName != "" {
		if !first {
			b.WriteByte(',')
		}
		b.WriteString(extraName)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(extraVal))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func (r *Registry) NewCounter(name, help string, labelNames ...string) *CounterVec {
	c := &CounterVec{
		name:    name,
		help:    help,
		labels:  append([]string(nil), labelNames...),
		samples: make(map[string]*sample),
	}
	r.mu.Lock()
	r.counters = append(r.counters, c)
	r.mu.Unlock()
	return c
}

func (r *Registry) NewGauge(name, help string, labelNames ...string) *GaugeVec {
	g := &GaugeVec{
		name:    name,
		help:    help,
		labels:  append([]string(nil), labelNames...),
		samples: make(map[string]*sample),
	}
	r.mu.Lock()
	r.gauges = append(r.gauges, g)
	r.mu.Unlock()
	return g
}

func (r *Registry) NewHistogram(name, help string, buckets []float64, labelNames ...string) *HistogramVec {
	sorted := append([]float64(nil), buckets...)
	if len(sorted) == 0 {
		sorted = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	}
	sort.Float64s(sorted)
	h := &HistogramVec{
		name:    name,
		help:    help,
		labels:  append([]string(nil), labelNames...),
		buckets: sorted,
		samples: make(map[string]*histSample),
	}
	r.mu.Lock()
	r.histograms = append(r.histograms, h)
	r.mu.Unlock()
	return h
}

func (c *CounterVec) Inc(labels map[string]string) {
	c.Add(labels, 1)
}

func (c *CounterVec) Add(labels map[string]string, v float64) {
	if c == nil || v < 0 {
		return
	}
	key := labelKey(c.labels, labels)
	c.mu.Lock()
	s := c.samples[key]
	if s == nil {
		s = &sample{labels: cloneLabels(c.labels, labels)}
		c.samples[key] = s
	}
	s.value += v
	c.mu.Unlock()
}

func (g *GaugeVec) Inc(labels map[string]string) { g.Add(labels, 1) }
func (g *GaugeVec) Dec(labels map[string]string) { g.Add(labels, -1) }

func (g *GaugeVec) Add(labels map[string]string, v float64) {
	if g == nil {
		return
	}
	key := labelKey(g.labels, labels)
	g.mu.Lock()
	s := g.samples[key]
	if s == nil {
		s = &sample{labels: cloneLabels(g.labels, labels)}
		g.samples[key] = s
	}
	s.value += v
	g.mu.Unlock()
}

func (h *HistogramVec) Observe(labels map[string]string, v float64) {
	if h == nil {
		return
	}
	key := labelKey(h.labels, labels)
	h.mu.Lock()
	s := h.samples[key]
	if s == nil {
		s = &histSample{
			labels: cloneLabels(h.labels, labels),
			counts: make([]uint64, len(h.buckets)),
		}
		h.samples[key] = s
	}
	for i, bound := range h.buckets {
		if v <= bound {
			s.counts[i]++
		}
	}
	s.sum += v
	s.total++
	h.mu.Unlock()
}

func (r *Registry) Render() string {
	r.mu.RLock()
	counters := append([]*CounterVec(nil), r.counters...)
	gauges := append([]*GaugeVec(nil), r.gauges...)
	histograms := append([]*HistogramVec(nil), r.histograms...)
	r.mu.RUnlock()

	var buf bytes.Buffer
	for _, c := range counters {
		writeCounterOrGauge(&buf, c.name, c.help, TypeCounter, c.labels, &c.mu, c.samples)
	}
	for _, g := range gauges {
		writeCounterOrGauge(&buf, g.name, g.help, TypeGauge, g.labels, &g.mu, g.samples)
	}
	for _, h := range histograms {
		writeHistogram(&buf, h)
	}
	return buf.String()
}

func writeCounterOrGauge(buf *bytes.Buffer, name, help string, kind MetricType, labelNames []string, mu *sync.Mutex, samples map[string]*sample) {
	fmt.Fprintf(buf, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	mu.Lock()
	keys := make([]string, 0, len(samples))
	for k := range samples {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := samples[k]
		fmt.Fprintf(buf, "%s%s %s\n", name, formatLabels(labelNames, s.labels, "", ""), strconv.FormatFloat(s.value, 'g', -1, 64))
	}
	mu.Unlock()
}

func writeHistogram(buf *bytes.Buffer, h *HistogramVec) {
	fmt.Fprintf(buf, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	h.mu.Lock()
	keys := make([]string, 0, len(h.samples))
	for k := range h.samples {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := h.samples[k]
		for i, bound := range h.buckets {
			fmt.Fprintf(buf, "%s_bucket%s %d\n", h.name, formatLabels(h.labels, s.labels, "le", strconv.FormatFloat(bound, 'g', -1, 64)), s.counts[i])
		}
		fmt.Fprintf(buf, "%s_bucket%s %d\n", h.name, formatLabels(h.labels, s.labels, "le", "+Inf"), s.total)
		fmt.Fprintf(buf, "%s_sum%s %s\n", h.name, formatLabels(h.labels, s.labels, "", ""), strconv.FormatFloat(s.sum, 'g', -1, 64))
		fmt.Fprintf(buf, "%s_count%s %d\n", h.name, formatLabels(h.labels, s.labels, "", ""), s.total)
	}
	h.mu.Unlock()
}

func Handler(registries ...*Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		var out strings.Builder
		for _, reg := range registries {
			if reg != nil {
				out.WriteString(reg.Render())
			}
		}
		samples := []runtimemetrics.Sample{
			{Name: "/sched/goroutines:goroutines"},
			{Name: "/memory/classes/heap/objects:bytes"},
		}
		runtimemetrics.Read(samples)
		out.WriteString("# HELP go_goroutines Number of goroutines that currently exist\n# TYPE go_goroutines gauge\n")
		fmt.Fprintf(&out, "go_goroutines %d\n", samples[0].Value.Uint64())
		out.WriteString("# HELP go_memstats_alloc_bytes Number of bytes allocated and still in use\n# TYPE go_memstats_alloc_bytes gauge\n")
		fmt.Fprintf(&out, "go_memstats_alloc_bytes %d\n", samples[1].Value.Uint64())
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(out.String()))
	}
}

type BrokerMetrics struct {
	Registry               *Registry
	RequestsTotal          *CounterVec
	RequestDurationSeconds *HistogramVec
	UpstreamTTFBSeconds    *HistogramVec
	InflightRequests       *GaugeVec
	UpstreamErrorsTotal    *CounterVec
	BudgetRejectionsTotal  *CounterVec
	MeteringErrorsTotal    *CounterVec
}

func NewBrokerMetrics() *BrokerMetrics {
	reg := NewRegistry()
	return &BrokerMetrics{
		Registry: reg,
		RequestsTotal: reg.NewCounter(
			"llm_broker_requests_total",
			"Total HTTP requests handled by llm-broker",
			"route", "method", "status_class",
		),
		RequestDurationSeconds: reg.NewHistogram(
			"llm_broker_request_duration_seconds",
			"Duration of llm-broker HTTP requests in seconds",
			[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
			"route", "status_class",
		),
		UpstreamTTFBSeconds: reg.NewHistogram(
			"llm_broker_upstream_ttfb_seconds",
			"Time to receive upstream provider response headers in seconds",
			[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
			"provider", "status_class",
		),
		InflightRequests: reg.NewGauge(
			"llm_broker_inflight_requests",
			"Number of in-flight llm-broker proxy requests",
			"route",
		),
		UpstreamErrorsTotal: reg.NewCounter(
			"llm_broker_upstream_errors_total",
			"Total upstream provider errors in llm-broker",
			"provider", "reason",
		),
		BudgetRejectionsTotal: reg.NewCounter(
			"llm_broker_budget_rejections_total",
			"Total llm-broker requests rejected due to budget or grant limits",
			"reason",
		),
		MeteringErrorsTotal: reg.NewCounter(
			"llm_broker_metering_errors_total",
			"Total usage metering failures recorded by llm-broker",
		),
	}
}
