package gateway

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics are the gateway's Prometheus series. Names are referenced by the
// Grafana dashboard in deploy/grafana; a test keeps the two in step.
type Metrics struct {
	Requests        *prometheus.CounterVec
	Duration        *prometheus.HistogramVec
	TTFT            *prometheus.HistogramVec
	TokensPerSecond *prometheus.HistogramVec
	Tokens          *prometheus.CounterVec
	Cache           *prometheus.CounterVec
	Fallbacks       *prometheus.CounterVec
	UpstreamErrors  *prometheus.CounterVec
	BudgetRejects   *prometheus.CounterVec
	BreakerState    *prometheus.GaugeVec
	InFlight        prometheus.Gauge
}

var latencyBuckets = []float64{.025, .05, .1, .25, .5, 1, 2, 4, 8, 15, 30, 60, 120}

// NewMetrics registers the series on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_requests_total", Help: "Requests by endpoint, requested model, key, status code and cache result.",
		}, []string{"endpoint", "model", "key", "code", "cache"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_request_duration_seconds", Help: "Full request duration, including streaming.", Buckets: latencyBuckets,
		}, []string{"endpoint", "model"}),
		TTFT: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_ttft_seconds", Help: "Time from request arrival to the first content token of a streamed response.", Buckets: latencyBuckets,
		}, []string{"target"}),
		TokensPerSecond: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_tokens_per_second", Help: "Completion tokens per second after the first token.",
			Buckets: []float64{1, 2, 5, 10, 20, 40, 60, 80, 120, 200},
		}, []string{"target"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_tokens_total", Help: "Tokens used per key, requested model and kind (prompt or completion).",
		}, []string{"key", "model", "kind"}),
		Cache: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_cache_requests_total", Help: "Cache lookups by result (HIT, MISS, BYPASS).",
		}, []string{"result"}),
		Fallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_fallbacks_total", Help: "Times a target was given up on before the first byte, by reason.",
		}, []string{"from", "reason"}),
		UpstreamErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_upstream_errors_total", Help: "Upstream failures by target and reason, including mid-stream breaks.",
		}, []string{"target", "reason"}),
		BudgetRejects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_budget_rejections_total", Help: "Requests refused with 429 because a daily budget was spent.",
		}, []string{"key", "kind"}),
		BreakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_breaker_state", Help: "Circuit state per target: 0 closed, 1 open, 2 half-open.",
		}, []string{"target"}),
		InFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_in_flight_requests", Help: "Requests being served now.",
		}),
	}
	reg.MustRegister(m.Requests, m.Duration, m.TTFT, m.TokensPerSecond, m.Tokens, m.Cache,
		m.Fallbacks, m.UpstreamErrors, m.BudgetRejects, m.BreakerState, m.InFlight,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// configuredReasons are the failures exported at zero for every target in a route: all that reasonOf
// returns, with the status codes a backend or a proxy in front of it usually sends. Any other
// status_<code> still starts at its first failure.
var configuredReasons = []string{
	"connect", "ttft_timeout", "mid_stream",
	"status_429", "status_500", "status_502", "status_503", "status_504",
}

// startErrorsAtZero exports a target's error counters before its first error. Prometheus cannot see
// an increase in a series that has just appeared, so a counter that starts at its first failure hides
// that failure, and any other before the next scrape, from the alerts.
func (m *Metrics) startErrorsAtZero(target string, reasons ...string) {
	for _, r := range reasons {
		m.UpstreamErrors.WithLabelValues(target, r)
	}
}
