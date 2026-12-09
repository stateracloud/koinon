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
}

// Results of a request, the label values of Requests.
const (
	resOK       = "ok"
	resRefused  = "refused"
	resUpstream = "upstream_error"
	resFailed   = "failed" // a stream cut or an error event
	resCanceled = "canceled"
	resBudget   = "budget_exceeded" // the key's spend reached its limit; the provider was not called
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
	}
	for _, r := range []string{resOK, resRefused, resUpstream, resFailed, resCanceled, resBudget} {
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
	if reg != nil {
		reg.MustRegister(m.Requests, m.Config, m.KeyEcho, m.ActorKeys)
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
