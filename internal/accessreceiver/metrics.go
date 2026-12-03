package accessreceiver

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the receiver's Prometheus metrics. Labels are limited to fixed
// vocabularies: no account, domain, node or token ever becomes a label.
type Metrics struct {
	ingestTotal   *prometheus.CounterVec
	eventsTotal   prometheus.Counter
	skippedTotal  *prometheus.CounterVec
	queryTotal    *prometheus.CounterVec
	queryDuration *prometheus.HistogramVec
}

// NewMetrics registers the metrics on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		ingestTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mu_access_ingest_total",
			Help: "Deliveries handled, by result (ok, duplicate, or the Connect error code).",
		}, []string{"result"}),
		eventsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mu_access_events_ingested_total",
			Help: "Access events stored.",
		}),
		skippedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mu_access_events_skipped_total",
			Help: "Log lines skipped, by reason.",
		}, []string{"reason"}),
		queryTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mu_access_query_total",
			Help: "Statistics queries, by rpc and result.",
		}, []string{"rpc", "result"}),
		queryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mu_access_query_duration_seconds",
			Help:    "Statistics query latency, by rpc.",
			Buckets: prometheus.DefBuckets,
		}, []string{"rpc"}),
	}
	if reg != nil {
		reg.MustRegister(m.ingestTotal, m.eventsTotal, m.skippedTotal, m.queryTotal, m.queryDuration)
	}
	return m
}

func resultLabel(err error) string {
	if err == nil {
		return "ok"
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code().String()
	}
	return "unknown"
}

func (m *Metrics) observeIngest(res IngestResult, err error) {
	if m == nil {
		return
	}
	switch {
	case err != nil:
		m.ingestTotal.WithLabelValues(resultLabel(err)).Inc()
	case res.Duplicate:
		m.ingestTotal.WithLabelValues("duplicate").Inc()
	default:
		m.ingestTotal.WithLabelValues("ok").Inc()
		m.eventsTotal.Add(float64(res.Accepted))
		for reason, n := range res.Skipped {
			m.skippedTotal.WithLabelValues(reason).Add(float64(n))
		}
	}
}

func (m *Metrics) observeQuery(rpc string, seconds float64, err error) {
	if m == nil {
		return
	}
	m.queryTotal.WithLabelValues(rpc, resultLabel(err)).Inc()
	m.queryDuration.WithLabelValues(rpc).Observe(seconds)
}
