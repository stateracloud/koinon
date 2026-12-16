// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/modelformat"
)

// Metrics are the model path's counters. Labels come from fixed sets only (ADR 0023): never an org,
// agent, key, model or run ID.
type Metrics struct {
	Requests *prometheus.CounterVec // by result and provider type
	// Refusals counts the requests that the gateway refused itself, by reason (issue #1840). Each is also a
	// request with the result refused.
	Refusals *prometheus.CounterVec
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
	// RequestDuration is the time of a model call from its arrival at the gateway to the end of its answer (to the
	// head of an error answer), by result and provider type (#1839). Only a call that the gateway sent to a
	// provider has one: a refusal of the gateway has none.
	RequestDuration *prometheus.HistogramVec
	// UpstreamDuration is the time of the same call from the moment the gateway sends it to the provider, by result
	// and provider type. The difference to RequestDuration is the gateway's own time before the send.
	UpstreamDuration *prometheus.HistogramVec
	// TimeToFirstToken is the time from the arrival of a streamed call to the first bytes of its answer's body from
	// the provider (the client can get them a little later: the gateway holds back a partial event), by
	// provider type and format. An answer that is not a stream has none.
	TimeToFirstToken *prometheus.HistogramVec
}

// DurationBuckets are the bounds of RequestDuration and UpstreamDuration, in seconds: the OTel GenAI buckets of
// gen_ai.client.operation.duration and gen_ai.server.request.duration, with 120, 300 and 600 added, because a model
// call may last up to MaxStream (600 s). The bounds assume the default: with a longer --max-stream, a longer
// call counts in the +Inf bucket only.
var DurationBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}

// TTFTBuckets are the bounds of TimeToFirstToken, in seconds: the OTel GenAI buckets of
// gen_ai.server.time_to_first_token, with 30, 60 and 120 added for a model that thinks before its first token.
var TTFTBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// Results of a request, the label values of Requests.
const (
	resOK      = "ok"
	resRefused = "refused"
	// resUpstream: the provider failed after the connection and before its answer's head: a reset, an EOF, or no
	// head in time (issue #1840 split the other causes out).
	resUpstream = "upstream_error"
	resFailed   = "failed" // a stream cut or an error event
	resCanceled = "canceled"
	resBudget   = "budget_exceeded" // the key's spend reached its limit; the provider was not called
	// resUnavailable: the breaker of the provider entry is open; the provider was not called.
	resUnavailable = "provider_unavailable"
	// resBusy: a cap of the gateway copy was full (#1836); the provider was not called.
	resBusy = "busy"
	// The provider answered with an error status: 429, another 4xx, or 5xx (also a status below 200).
	resProvider429 = "provider_429"
	resProvider4xx = "provider_4xx"
	resProvider5xx = "provider_5xx"
	// resRedirect: the provider answered with a redirect, which the gateway never follows.
	resRedirect = "provider_redirect"
	// resConnect: the gateway could not connect to the provider: a refused or timed-out dial, a DNS failure, a
	// refusal of the URL policy or a failed TLS handshake. The log line names which (failkind).
	resConnect = "connect_error"
	// resGateway: a fault of the gateway itself, such as a provider key that it cannot read. The provider was
	// not called.
	resGateway = "gateway_error"
)

// results is every result, so each series exists from the start.
var results = []string{
	resOK, resRefused, resUpstream, resFailed, resCanceled, resBudget, resUnavailable, resBusy,
	resProvider429, resProvider4xx, resProvider5xx, resRedirect, resConnect, resGateway,
}

// Provider types, the label values of Requests. The type of a provider entry is open text, so a type that is not
// a known one is "other"; a request refused before its provider is known is "none".
const (
	ptypeNone  = "none"
	ptypeOther = "other"
)

var providerTypes = []string{modelformat.ProviderAnthropic, modelformat.ProviderOpenAI, modelformat.ProviderOpenRouter, ptypeOther, ptypeNone}

// providerType is the label value of a provider entry's type.
func providerType(t string) string {
	switch t {
	case modelformat.ProviderAnthropic, modelformat.ProviderOpenAI, modelformat.ProviderOpenRouter:
		return t
	}
	return ptypeOther
}

// Reasons of a refusal, the label values of Refusals. The set is fixed (ADR 0023).
const (
	refDraining      = "draining"
	refKeyElsewhere  = "key_in_other_header"
	refNoKey         = "no_key"
	refActorToken    = "actor_token"
	refNoAgentKey    = "no_agent_key"
	refUnknownKey    = "unknown_key"
	refNoRoute       = "no_route"
	refMethod        = "method"
	refTooLarge      = "body_too_large"
	refNotJSON       = "not_json"
	refModelNotFound = "model_not_found"
	refField         = "field_not_allowed"
	refRequestRule   = "request_rule"
	refRewrite       = "rewrite"
	// refBodyTimeout: the request body was not read whole before its deadline (#1836). It is not final.
	refBodyTimeout = "body_timeout"
)

var refusalReasons = []string{
	refDraining, refKeyElsewhere, refNoKey, refActorToken, refNoAgentKey, refUnknownKey, refNoRoute, refMethod,
	refTooLarge, refNotJSON, refModelNotFound, refField, refRequestRule, refRewrite, refBodyTimeout,
}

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
			Help: "Model requests by result and provider type (none: refused before the provider was known).",
		}, []string{"result", "provider_type"}),
		Refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_model_refusals_total",
			Help: "Model requests that koinon-gateway refused itself, by reason.",
		}, []string{"reason"}),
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
		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "koinon_gateway_model_request_duration_seconds",
			Help:    "Time of the model calls that went to a provider, from their arrival at the gateway to the end of the answer, by result and provider type.",
			Buckets: DurationBuckets,
		}, []string{"result", "provider_type"}),
		UpstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "koinon_gateway_model_upstream_duration_seconds",
			Help:    "Time of the model calls from their send to the provider to the end of the answer, by result and provider type.",
			Buckets: DurationBuckets,
		}, []string{"result", "provider_type"}),
		TimeToFirstToken: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "koinon_gateway_model_time_to_first_token_seconds",
			Help:    "Time of the streamed model calls from their arrival at the gateway to the first bytes of the answer's body from the provider, by provider type and format.",
			Buckets: TTFTBuckets,
		}, []string{"provider_type", "format"}),
	}
	for _, r := range results {
		for _, t := range providerTypes {
			m.Requests.WithLabelValues(r, t)
		}
	}
	for _, r := range refusalReasons {
		m.Refusals.WithLabelValues(r)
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
		reg.MustRegister(m.Requests, m.Refusals, m.Config, m.KeyEcho, m.ActorKeys, m.BreakerOpens, m.BreakersOpen,
			m.CallsInFlight, m.BytesInFlight, m.CallsRefusedBusy, m.AnswersUnbuffered,
			m.RequestDuration, m.UpstreamDuration, m.TimeToFirstToken)
	}
	return m
}

func (m *Metrics) request(result, ptype string) {
	if m != nil {
		m.Requests.WithLabelValues(result, ptype).Inc()
	}
}

func (m *Metrics) refusal(reason string) {
	if m != nil {
		m.Refusals.WithLabelValues(reason).Inc()
	}
}

// latency observes the times of a call that went to a provider. ttft is 0 for an answer that is not a stream, or
// a stream whose body gave no bytes.
func (m *Metrics) latency(result, ptype string, format modelformat.Format, total, upstream, ttft time.Duration) {
	if m == nil {
		return
	}
	m.RequestDuration.WithLabelValues(result, ptype).Observe(total.Seconds())
	m.UpstreamDuration.WithLabelValues(result, ptype).Observe(upstream.Seconds())
	if ttft > 0 {
		m.TimeToFirstToken.WithLabelValues(ptype, formatLabel(format)).Observe(ttft.Seconds())
	}
}

// formatLabel is the label value of a format: one of the known formats, or "other".
func formatLabel(f modelformat.Format) string {
	switch f {
	case modelformat.OpenAI, modelformat.Anthropic, modelformat.Responses:
		return string(f)
	}
	return ptypeOther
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
