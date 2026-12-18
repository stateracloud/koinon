// SPDX-License-Identifier: Apache-2.0

package egresscallout

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// metrics of the callout. The labels are fixed sets (ADR 0023): no actor, org or host.
type metrics struct {
	decisions  *prometheus.CounterVec
	seconds    prometheus.Histogram
	unexpected prometheus.Counter
	refusedTLS *prometheus.CounterVec
	// reloadFailures counts the reads of a changed TLS file that did not load, by file (server_certificate,
	// client_ca). The listener then keeps the last good one.
	reloadFailures *prometheus.CounterVec
	// lateDecisions is the number of decisions that run longer than the limit now. While it is above zero the health
	// service reports NOT_SERVING.
	lateDecisions prometheus.Gauge
}

func newMetrics(reg prometheus.Registerer) (*metrics, error) {
	m := &metrics{
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_egress_callout_decisions_total",
			Help: "Decisions of the egress callout, by reason (gateway_listener is the one allowed reason).",
		}, []string{"reason"}),
		seconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "koinon_egress_callout_decision_seconds",
			Help:    "Time of one decision of the egress callout, from the request headers to the answer.",
			Buckets: []float64{0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.05, 0.25, 1},
		}),
		unexpected: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "koinon_egress_callout_unexpected_messages_total",
			Help: "ext_proc messages other than request headers; each ends its stream with an error, so Substrate refuses the request.",
		}),
		refusedTLS: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_egress_callout_refused_clients_total",
			Help: "TLS clients that the egress callout refused, by reason (no_certificate, untrusted, not_allowed, unavailable).",
		}, []string{"reason"}),
		reloadFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_egress_callout_tls_reload_failures_total",
			Help: "Reads of a TLS file of the egress callout that did not load, by file (server_certificate, client_ca). The callout keeps the last good file.",
		}, []string{"file"}),
		lateDecisions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "koinon_egress_callout_late_decisions",
			Help: "Decisions of the egress callout that run longer than the decision limit now. Above zero, the copy reports NOT_SERVING and not ready.",
		}),
	}
	for _, f := range tlsFiles {
		m.reloadFailures.WithLabelValues(f)
	}
	for _, r := range route.CalloutReasons() {
		m.decisions.WithLabelValues(string(r))
	}
	for _, r := range clientRefusals {
		m.refusedTLS.WithLabelValues(r)
	}
	if reg == nil {
		return m, nil
	}
	for _, c := range []prometheus.Collector{m.decisions, m.seconds, m.unexpected, m.refusedTLS, m.reloadFailures, m.lateDecisions} {
		if err := reg.Register(c); err != nil {
			return nil, err
		}
	}
	return m, nil
}
