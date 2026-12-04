// Package metrics exposes the run, queue, HTTP and store signals of the
// server as Prometheus metrics.
//
// It owns its registry instead of the package-level default one: tests can
// build one per case, and nothing else can leak collectors into the exposed
// output. A nil *Metrics is a no-op recorder, so call sites never branch.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// stepBuckets keeps run length readable: most runs stop after a handful of
// steps, and the cap is agent.max_steps.
var stepBuckets = []float64{1, 2, 3, 4, 6, 8, 13, 21}

// Metrics is the set of collectors exposed on /metrics. Labels only carry
// bounded values: route patterns, statuses and closed enums.
type Metrics struct {
	reg *prometheus.Registry

	runsTotal         *prometheus.CounterVec
	runDuration       prometheus.Histogram
	runSteps          prometheus.Histogram
	queueDepth        prometheus.Gauge
	queueOldest       prometheus.Gauge
	inflight          prometheus.Gauge
	admissionRejected *prometheus.CounterVec
	httpRequests      *prometheus.CounterVec
	httpDuration      *prometheus.HistogramVec
	tokens            *prometheus.CounterVec
	storeErrors       *prometheus.CounterVec
}

// New builds a registry with every collector registered.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		runsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "simpleagent_runs_total",
			Help: "Terminal runs by final state.",
		}, []string{"status"}),
		runDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "simpleagent_run_duration_seconds",
			Help:    "Wall-clock duration of a run, from start to terminal state.",
			Buckets: prometheus.DefBuckets,
		}),
		runSteps: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "simpleagent_run_steps",
			Help:    "Agent steps used by a run.",
			Buckets: stepBuckets,
		}),
		queueDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "simpleagent_queue_depth",
			Help: "Runs waiting in the store queue, across replicas.",
		}),
		queueOldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "simpleagent_queue_oldest_seconds",
			Help: "Age of the oldest queued run, zero when the queue is empty.",
		}),
		inflight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "simpleagent_inflight_runs",
			Help: "Runs executing in this process.",
		}),
		admissionRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "simpleagent_admission_rejected_total",
			Help: "Runs rejected before they were queued, by reason.",
		}, []string{"reason"}),
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "simpleagent_http_requests_total",
			Help: "HTTP requests by route pattern and status.",
		}, []string{"route", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "simpleagent_http_request_duration_seconds",
			Help:    "HTTP request latency by route pattern.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "simpleagent_llm_tokens_total",
			Help: "LLM tokens settled by finished runs, by kind.",
		}, []string{"kind"}),
		storeErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "simpleagent_store_errors_total",
			Help: "Failed store operations by operation name.",
		}, []string{"op"}),
	}
	m.reg.MustRegister(
		m.runsTotal, m.runDuration, m.runSteps,
		m.queueDepth, m.queueOldest, m.inflight, m.admissionRejected,
		m.httpRequests, m.httpDuration, m.tokens, m.storeErrors,
	)
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// Registry exposes the collectors for tests and for embedding in another
// registry.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// RunFinished records one terminal run.
func (m *Metrics) RunFinished(status string, duration time.Duration, steps int) {
	if m == nil {
		return
	}
	m.runsTotal.WithLabelValues(status).Inc()
	m.runDuration.Observe(duration.Seconds())
	m.runSteps.Observe(float64(steps))
}

// RunsInterrupted counts runs a replica closed because their lease went
// stale. They never reach RunFinished: no worker on this process finished them.
func (m *Metrics) RunsInterrupted(count int) {
	if m == nil || count <= 0 {
		return
	}
	m.runsTotal.WithLabelValues("interrupted").Add(float64(count))
}

// Tokens records the token accounting a run settled.
func (m *Metrics) Tokens(prompt, completion int) {
	if m == nil {
		return
	}
	if prompt > 0 {
		m.tokens.WithLabelValues("prompt").Add(float64(prompt))
	}
	if completion > 0 {
		m.tokens.WithLabelValues("completion").Add(float64(completion))
	}
}

// QueueDepth records how many runs wait in the store queue.
func (m *Metrics) QueueDepth(depth int) {
	if m == nil {
		return
	}
	m.queueDepth.Set(float64(depth))
}

// QueueOldest records the age of the oldest queued run.
func (m *Metrics) QueueOldest(age time.Duration) {
	if m == nil {
		return
	}
	m.queueOldest.Set(age.Seconds())
}

// Inflight moves the in-process execution gauge by delta.
func (m *Metrics) Inflight(delta int) {
	if m == nil {
		return
	}
	m.inflight.Add(float64(delta))
}

// AdmissionRejected counts one run refused before it was queued.
func (m *Metrics) AdmissionRejected(reason string) {
	if m == nil {
		return
	}
	m.admissionRejected.WithLabelValues(reason).Inc()
}

// HTTPRequest records one served request. route must be a route pattern, not a
// raw path, so the label stays bounded.
func (m *Metrics) HTTPRequest(route string, status int, duration time.Duration) {
	if m == nil {
		return
	}
	m.httpRequests.WithLabelValues(route, strconv.Itoa(status)).Inc()
	m.httpDuration.WithLabelValues(route).Observe(duration.Seconds())
}

// StoreError counts one failed store operation. It implements
// store.ErrorReporter.
func (m *Metrics) StoreError(op string) {
	if m == nil {
		return
	}
	m.storeErrors.WithLabelValues(op).Inc()
}
