package server

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/ravistakumar/holdfast/api"
)

// Metrics counts operations and exposes them in the Prometheus text format.
// It is an api.Meter: the same hook a billing system would use, which keeps
// that hook honest.
//
// It is hand-rolled rather than built on a client library because it needs
// one counter and one histogram, and Holdfast has no dependencies.
type Metrics struct {
	start   time.Time
	version string

	mu    sync.Mutex
	calls map[callKey]uint64
	hists map[string]*histogram
}

type callKey struct{ operation, code string }

// buckets are the latency histogram's upper bounds, in seconds.
var buckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type histogram struct {
	counts []uint64 // one per bucket, not cumulative
	sum    float64
	total  uint64
}

// NewMetrics returns an empty metrics registry.
func NewMetrics(version string) *Metrics {
	return &Metrics{start: time.Now(), version: version, calls: make(map[callKey]uint64), hists: make(map[string]*histogram)}
}

// RecordUsage implements api.Meter.
func (m *Metrics) RecordUsage(_ context.Context, c api.Call) {
	code := string(c.Code)
	if code == "" {
		code = "ok"
	}
	op := c.Operation
	if c.Code == "unknown_operation" {
		op = "unknown" // caller-supplied names must not become label values
	}
	secs := c.Duration.Seconds()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[callKey{op, code}]++
	h := m.hists[op]
	if h == nil {
		h = &histogram{counts: make([]uint64, len(buckets))}
		m.hists[op] = h
	}
	for i, le := range buckets {
		if secs <= le {
			h.counts[i]++
			break
		}
	}
	h.sum += secs
	h.total++
}

// Write renders all metrics in the Prometheus text exposition format.
func (m *Metrics) Write(w io.Writer, namespaces int) {
	fmt.Fprintf(w, "# HELP holdfast_build_info Build information.\n# TYPE holdfast_build_info gauge\nholdfast_build_info{version=%q} 1\n", m.version)
	fmt.Fprintf(w, "# HELP holdfast_uptime_seconds Seconds since the server started.\n# TYPE holdfast_uptime_seconds gauge\nholdfast_uptime_seconds %.0f\n", time.Since(m.start).Seconds())
	fmt.Fprintf(w, "# HELP holdfast_namespaces Namespaces on disk.\n# TYPE holdfast_namespaces gauge\nholdfast_namespaces %d\n", namespaces)

	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]callKey, 0, len(m.calls))
	for k := range m.calls {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].operation != keys[j].operation {
			return keys[i].operation < keys[j].operation
		}
		return keys[i].code < keys[j].code
	})
	fmt.Fprint(w, "# HELP holdfast_operations_total Operations completed, by operation and result code.\n# TYPE holdfast_operations_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(w, "holdfast_operations_total{operation=%q,code=%q} %d\n", k.operation, k.code, m.calls[k])
	}

	ops := make([]string, 0, len(m.hists))
	for op := range m.hists {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	fmt.Fprint(w, "# HELP holdfast_operation_duration_seconds Time to complete an operation.\n# TYPE holdfast_operation_duration_seconds histogram\n")
	for _, op := range ops {
		h := m.hists[op]
		cum := uint64(0)
		for i, le := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(w, "holdfast_operation_duration_seconds_bucket{operation=%q,le=%q} %d\n", op, strconv.FormatFloat(le, 'g', -1, 64), cum)
		}
		fmt.Fprintf(w, "holdfast_operation_duration_seconds_bucket{operation=%q,le=\"+Inf\"} %d\n", op, h.total)
		fmt.Fprintf(w, "holdfast_operation_duration_seconds_sum{operation=%q} %g\n", op, h.sum)
		fmt.Fprintf(w, "holdfast_operation_duration_seconds_count{operation=%q} %d\n", op, h.total)
	}
}
