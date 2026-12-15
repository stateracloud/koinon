// SPDX-License-Identifier: Apache-2.0

package modelgateway

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the model path's counters. Labels come from fixed sets only (ADR 0023): never an org,
// agent, key, model or run ID.
type Metrics struct {
	Requests *prometheus.CounterVec // by result
	Config   *prometheus.CounterVec // by reason
	KeyEcho  *prometheus.CounterVec // by answer: a response that carried the provider key (#1332)
	// ActorKeys counts the requests that an actor JWT identifies, by the key they are charged to
	// (ADR 0073 decision 7): the run's key, the agent's key for an actor bound to no run, or the agent's
	// key because the State holds no key of the actor's run (a fallback: the record names no run).
	ActorKeys *prometheus.CounterVec
	// BreakerOpens counts the openings of the provider circuit breakers (ADR 0097, amendment of 2026-12-13),
	// by why: 5 failures in a row while closed, or a failed half-open probe.
	BreakerOpens *prometheus.CounterVec
	// BreakersOpen is how many breakers of this gateway copy are open or half-open now.
	BreakersOpen prometheus.Gauge
	// CallsInFlight is how many model calls of this gateway copy hold a slot now: a stream is a call (#1836).
	CallsInFlight prometheus.Gauge
	// BytesInFlight is how many bytes of the byte budget the calls of this gateway copy hold now.
	BytesInFlight prometheus.Gauge
	// CallsRefusedBusy counts the calls refused with 503 because a cap of the copy was full, by cap: calls or bytes.
	CallsRefusedBusy *prometheus.CounterVec
	// AnswersUnbuffered counts the answers that passed through as they came because the byte budget had no room to
	// hold them, by answer: a JSON answer, or a stream event.
	AnswersUnbuffered *prometheus.CounterVec
}

// Results of a request, the label values of Requests.
const (
	resOK       = "ok"
	resRefused  = "refused"
	resUpstream = "upstream_error"
	resFailed   = "failed" // a stream cut or an error event
	resCanceled = "canceled"
	resBudget   = "budget_exceeded" // the key's spend reached its limit; the provider was not called
	// resUnavailable: the breaker of the provider entry is open; the provider was not called.
	resUnavailable = "provider_unavailable"
	// resBusy: a cap of the gateway copy was full (#1836); the provider was not called.
	resBusy = "busy"
)

// Why a breaker opened, the label values of BreakerOpens.
const (
	openFailures = "failures" // 5 failures in a row while closed
	openProbe    = "probe"    // the half-open probe failed
)

// Keys of an actor's request, the label values of ActorKeys.
const (
	actorKeyRun     = "run"             // the key of the run the actor is bound to
	actorKeyAgent   = "agent"           // the agent's key: the actor is bound to no run
	actorKeyMissing = "run_key_missing" // the agent's key: the State holds no key of the actor's run
)

// Kinds of answer, the label values of KeyEcho.
const (
	answerSuccess = "success" // a 2xx answer
	answerError   = "error"   // a status of 400 or more
)

// NewMetrics registers the counters on reg (nil registers nothing).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_requests_total",
			Help: "Model requests by result.",
		}, []string{"result"}),
		Config: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_config_dropped_total",
			Help: "Model config entries left out of the applied config, by reason.",
		}, []string{"reason"}),
		KeyEcho: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_key_echo_total",
			Help: "Model responses whose headers or body carried the provider key back toward the agent, by answer.",
		}, []string{"answer"}),
		ActorKeys: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_actor_keys_total",
			Help: "Model requests of a Substrate actor by the key they are charged to: run, agent, or run_key_missing (the agent's key because the State holds no key of the actor's run).",
		}, []string{"key"}),
		BreakerOpens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_breaker_opens_total",
			Help: "Openings of the circuit breakers of the model providers, by why: failures (5 in a row) or probe (a failed half-open probe).",
		}, []string{"after"}),
		BreakersOpen: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "koinon_gateway_model_breakers_open",
			Help: "Circuit breakers of the model providers that are open or half-open in this gateway copy.",
		}),
		CallsInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "koinon_gateway_model_calls_in_flight",
			Help: "Model calls in flight in this gateway copy, open streams included.",
		}),
		BytesInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "koinon_gateway_model_bytes_in_flight",
			Help: "Bytes of the byte budget that the model calls of this gateway copy hold: request bodies, buffered JSON answers and open stream events.",
		}),
		CallsRefusedBusy: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_calls_refused_busy_total",
			Help: "Model calls refused with 503 because a cap of this gateway copy was full, by cap: calls or bytes.",
		}, []string{"cap"}),
		AnswersUnbuffered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_answers_unbuffered_total",
			Help: "Model answers that passed through as they came because the byte budget had no room to hold them, by answer: json or event.",
		}, []string{"answer"}),
	}
	for _, r := range []string{resOK, resRefused, resUpstream, resFailed, resCanceled, resBudget, resUnavailable, resBusy} {
		m.Requests.WithLabelValues(r)
	}
	for _, r := range []string{"base_url", "format", "price"} {
		m.Config.WithLabelValues(r)
	}
	for _, b := range []string{answerSuccess, answerError} {
		m.KeyEcho.WithLabelValues(b)
	}
	for _, k := range []string{actorKeyRun, actorKeyAgent, actorKeyMissing} {
		m.ActorKeys.WithLabelValues(k)
	}
	for _, a := range []string{openFailures, openProbe} {
		m.BreakerOpens.WithLabelValues(a)
	}
	for _, c := range []string{capCalls, capBytes} {
		m.CallsRefusedBusy.WithLabelValues(c)
	}
	for _, a := range []string{unbufferedJSON, unbufferedEvent} {
		m.AnswersUnbuffered.WithLabelValues(a)
	}
	if reg != nil {
		reg.MustRegister(m.Requests, m.Config, m.KeyEcho, m.ActorKeys, m.BreakerOpens, m.BreakersOpen, m.CallsInFlight,
			m.BytesInFlight, m.CallsRefusedBusy, m.AnswersUnbuffered)
	}
	return m
}

func (m *Metrics) request(result string) {
	if m != nil {
		m.Requests.WithLabelValues(result).Inc()
	}
}

func (m *Metrics) dropped(reason string) {
	if m != nil {
		m.Config.WithLabelValues(reason).Inc()
	}
}

func (m *Metrics) keyEcho(answer string) {
	if m != nil {
		m.KeyEcho.WithLabelValues(answer).Inc()
	}
}

func (m *Metrics) actorKey(key string) {
	if m != nil {
		m.ActorKeys.WithLabelValues(key).Inc()
	}
}

// breakerOpen counts an opening of a breaker, by why.
func (m *Metrics) breakerOpen(why string) {
	if m != nil {
		m.BreakerOpens.WithLabelValues(why).Inc()
	}
}

// breakerOpened and breakerClosed move the gauge of breakers that are not closed.
func (m *Metrics) breakerOpened() {
	if m != nil {
		m.BreakersOpen.Inc()
	}
}

func (m *Metrics) breakerClosed() {
	if m != nil {
		m.BreakersOpen.Dec()
	}
}

// callStarted and callEnded move the gauge of calls in flight.
func (m *Metrics) callStarted() {
	if m != nil {
		m.CallsInFlight.Inc()
	}
}

func (m *Metrics) callEnded() {
	if m != nil {
		m.CallsInFlight.Dec()
	}
}

// bytesHeld moves the gauge of the bytes that calls hold by n.
func (m *Metrics) bytesHeld(n int64) {
	if m != nil {
		m.BytesInFlight.Add(float64(n))
	}
}

// refusedBusy counts a call refused because the cap was full.
func (m *Metrics) refusedBusy(full string) {
	if m != nil {
		m.CallsRefusedBusy.WithLabelValues(full).Inc()
	}
}

// answerUnbuffered counts an answer that passed through because the byte budget had no room to hold it.
func (m *Metrics) answerUnbuffered(answer string) {
	if m != nil {
		m.AnswersUnbuffered.WithLabelValues(answer).Inc()
	}
}
