package proxy

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// Metrics are what an operator watches and the autoscaler reads. No label
// names a key, a team or a model: their number has no limit.
type Metrics struct {
	registry  *prometheus.Registry
	running   prometheus.Gauge
	answers   *prometheus.CounterVec
	held      prometheus.Counter
	settled   prometheus.Counter
	estimated prometheus.Counter
	unsettled prometheus.Counter
	overruns  prometheus.Counter
	admission prometheus.Histogram
	firstByte prometheus.Histogram
}

// NewMetrics returns the metrics on a registry of their own.
func NewMetrics() *Metrics {
	const ns = "iterion_llm_gateway"
	counter := func(name, help string) prometheus.Counter {
		return prometheus.NewCounter(prometheus.CounterOpts{Namespace: ns, Name: name, Help: help})
	}
	histogram := func(name, help string, buckets []float64) prometheus.Histogram {
		return prometheus.NewHistogram(prometheus.HistogramOpts{Namespace: ns, Name: name, Help: help, Buckets: buckets})
	}
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		running: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: ns, Name: "calls_running",
			Help: "Calls this replica carries. The autoscaler reads it."}),
		answers: prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: ns, Name: "answers_total",
			Help: "Answers by code: ok, or the error code the client received."}, []string{"code"}),
		held:      counter("held_euros_total", "Euros held before calls left."),
		settled:   counter("settled_euros_total", "Euros counted once calls ended."),
		estimated: counter("estimated_total", "Calls counted at what was held, because nobody reported their usage."),
		unsettled: counter("unsettled_total", "Settlements this replica gave up; a sweep counts what was held."),
		overruns:  counter("overruns_total", "Calls that cost more than was held for them. Their target is out of service."),
		admission: histogram("admission_seconds", "Time to hold a call on its budgets.", prometheus.ExponentialBuckets(0.005, 2, 12)),
		firstByte: histogram("provider_first_byte_seconds", "Time until the provider's status line.", prometheus.ExponentialBuckets(0.05, 2, 14)),
	}
	// At zero from the start: the first of these is an event an alert must see.
	for _, code := range []string{"ok", "busy", "gateway_error", "gateway_unavailable", "provider_error", "provider_misconfigured",
		"provider_timeout", "provider_unavailable", "provider_unreachable"} {
		m.answers.WithLabelValues(code)
	}
	m.registry.MustRegister(m.running, m.answers, m.held, m.settled, m.estimated, m.unsettled, m.overruns, m.admission, m.firstByte)
	return m
}

// WatchLedger adds the ledger's mode: 1 for the current one.
func (m *Metrics) WatchLedger(status func() ledger.Status) {
	for _, mode := range []ledger.Mode{ledger.ModeMajority, ledger.ModeDegraded, ledger.ModeRefusing} {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: "iterion_llm_gateway", Name: "ledger_mode",
			Help:        "The ledger's mode: majority, degraded (the primary alone counts) or refusing (every call is refused).",
			ConstLabels: prometheus.Labels{"mode": string(mode)},
		}, func() float64 {
			if status().Mode == mode {
				return 1
			}
			return 0
		}))
	}
}

// Handler serves the metrics. It belongs on an internal port.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
