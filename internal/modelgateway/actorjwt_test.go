// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

const (
	actorJWT       = "koinon_test_not-a-real-actor-jwt"
	unknownJWT     = "koinon_test_not-a-real-unknown-actor-jwt"
	unavailableJWT = "koinon_test_not-a-real-jwt-keys-down"
)

// logBuffer is a log sink that the handler goroutines and the spec can share.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeActors stands in for the Substrate identifier of the model audience.
type fakeActors map[string]actortoken.Actor

func (f fakeActors) Identify(token string) (actortoken.Actor, error) {
	switch token {
	case actortoken.Placeholder:
		return actortoken.Actor{}, actortoken.ErrPlaceholder
	case unknownJWT:
		return actortoken.Actor{}, actortoken.ErrUnknownActor
	case unavailableJWT:
		return actortoken.Actor{}, actortoken.ErrUnavailable
	}
	if a, ok := f[token]; ok {
		return a, nil
	}
	return actortoken.Actor{}, actortoken.ErrSignature
}

var _ = Describe("the actor JWT on the model listener (issue #1489)", func() {
	var (
		gw      *modelgateway.Gateway
		srv     *httptest.Server
		s       *sink
		cfg     gateway.ModelConfig
		mu      sync.Mutex
		upAuths []string
	)
	agent := gateway.AgentRef{Org: "acme", Name: "helper"}

	post := func(authorization string) *http.Response {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		return resp
	}

	BeforeEach(func() {
		upAuths = nil
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			upAuths = append(upAuths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
		}))
		DeferCleanup(up.Close)
		s = &sink{}
		gw = modelgateway.New(modelgateway.Options{Sink: s.put, Actors: fakeActors{
			actorJWT: {Org: "acme", Agent: "helper", Run: "r1"},
		}})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv = httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		cfg = gateway.ModelConfig{}
		cfg.Providers = []gateway.Provider{{Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}},
		}}}
	})

	It("serves a verified actor on its agent's key and never sends the JWT upstream", func(ctx SpecContext) {
		k, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		cfg.Keys = []gateway.Key{k.Key}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		resp := post("Bearer " + actorJWT)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		_, _ = io.Copy(io.Discard, resp.Body)
		Eventually(func() int { return len(s.of(k.Key.ID)) }).Should(Equal(1), "the usage counts against the agent's key")
		mu.Lock()
		defer mu.Unlock()
		Expect(upAuths).To(HaveLen(1))
		Expect(upAuths[0]).NotTo(ContainSubstring(actorJWT))
	})

	It("refuses the placeholder, an empty bearer, a bad token and no token with a final 401", func(ctx SpecContext) {
		k, _ := gateway.NewKey(agent)
		cfg.Keys = []gateway.Key{k.Key}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		for _, auth := range []string{"Bearer " + actortoken.Placeholder, "Bearer ", "Bearer koinon_test_not-a-real-bad-jwt", ""} {
			resp := post(auth)
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized), auth)
			Expect(gateway.DoNotRetry(resp.Header)).To(BeTrue(), auth)
		}
		Expect(s.of(k.ID)).To(BeEmpty())
	})

	It("refuses an unknown actor, and an agent without exactly one key, with a final 403", func(ctx SpecContext) {
		resp := post("Bearer " + unknownJWT)
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(gateway.DoNotRetry(resp.Header)).To(BeTrue())

		_, err := gw.ApplyModel(ctx, cfg) // no key for the agent
		Expect(err).NotTo(HaveOccurred())
		resp = post("Bearer " + actorJWT)
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))

		k1, _ := gateway.NewKey(agent)
		k2, _ := gateway.NewKey(agent)
		cfg.Keys = []gateway.Key{k1.Key, k2.Key}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		resp = post("Bearer " + actorJWT)
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden), "two keys: the gateway does not guess")
	})

	It("answers 503 without the do-not-retry marker when the issuer keys are not available", func() {
		resp := post("Bearer " + unavailableJWT)
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(gateway.DoNotRetry(resp.Header)).To(BeFalse())
	})

	It("still serves a gateway key", func(ctx SpecContext) {
		k, _ := gateway.NewKey(agent)
		cfg.Keys = []gateway.Key{k.Key}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		resp := post("Bearer " + k.Material)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
	})
})

// boundActors is the Substrate identifier of one actor whose run the test moves, as a new State
// revision moves the actor's binding (ADR 0073 decision 7).
type boundActors struct {
	mu    sync.Mutex
	actor actortoken.Actor
}

func (b *boundActors) Identify(token string) (actortoken.Actor, error) {
	if token != actorJWT {
		return actortoken.Actor{}, actortoken.ErrSignature
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.actor, nil
}

func (b *boundActors) bind(run string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.actor.Run = run
}

var _ = Describe("per-run keys on the model listener (ADR 0073 decision 7)", func() {
	const (
		runA = "0197a5c4-1d2e-7f00-8a00-00000000000a"
		runB = "0197a5c4-1d2e-7f00-8a00-00000000000b"
	)
	agent := gateway.AgentRef{Org: "acme", Name: "helper"}
	var (
		gw      *modelgateway.Gateway
		srv     *httptest.Server
		s       *sink
		actors  *boundActors
		cfg     gateway.ModelConfig
		met     *modelgateway.Metrics
		logs    *logBuffer
		release chan struct{}
		arrived chan struct{}
	)

	post := func() *http.Response {
		GinkgoHelper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+actorJWT)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	runKey := func(run string) gateway.Key {
		GinkgoHelper()
		k, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		k.Run = run
		return k.Key
	}
	runs := func() map[string]string {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := map[string]string{}
		for _, r := range s.recs {
			out[r.KeyID] = r.Run
		}
		return out
	}

	BeforeEach(func() {
		release, arrived = make(chan struct{}), make(chan struct{}, 4)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			arrived <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
		}))
		DeferCleanup(up.Close)
		s = &sink{}
		actors = &boundActors{actor: actortoken.Actor{Org: "acme", Agent: "helper"}}
		met, logs = modelgateway.NewMetrics(prometheus.NewRegistry()), &logBuffer{}
		gw = modelgateway.New(modelgateway.Options{
			Sink: s.put, Actors: actors, Metrics: met, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv = httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		cfg = gateway.ModelConfig{}
		cfg.Providers = []gateway.Provider{{Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}},
		}}}
	})

	It("charges a request to the run key it started with, also when it finishes after the next run's key replaced it", func(ctx SpecContext) {
		agentKey, a, b := runKey(""), runKey(runA), runKey(runB)
		cfg.Keys, cfg.RunKeys = []gateway.Key{agentKey}, []gateway.Key{a}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		actors.bind(runA)

		By("a request of run A is in flight")
		first := make(chan *http.Response, 1)
		go func() {
			defer GinkgoRecover()
			first <- post()
		}()
		Eventually(arrived).Should(Receive())

		By("run A ends: its key is revoked and the actor is bound to run B")
		cfg.RunKeys = []gateway.Key{b}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		actors.bind(runB)
		second := make(chan *http.Response, 1)
		go func() {
			defer GinkgoRecover()
			second <- post()
		}()
		Eventually(arrived).Should(Receive())

		close(release)
		for _, ch := range []chan *http.Response{first, second} {
			var resp *http.Response
			Eventually(ch).Should(Receive(&resp))
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		Eventually(runs).Should(Equal(map[string]string{a.ID: runA, b.ID: runB}))
		Expect(testutil.ToFloat64(met.ActorKeys.WithLabelValues("run"))).To(Equal(2.0))
	})

	It("serves an actor bound to no run on the agent's own key, with no run in the record", func(ctx SpecContext) {
		close(release)
		agentKey := runKey("")
		cfg.Keys, cfg.RunKeys = []gateway.Key{agentKey}, []gateway.Key{runKey(runA)}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		resp := post()
		Expect(resp.StatusCode).To(Equal(http.StatusOK), "a run key does not make the agent's own key ambiguous")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		Eventually(runs).Should(Equal(map[string]string{agentKey.ID: ""}))
		Expect(testutil.ToFloat64(met.ActorKeys.WithLabelValues("agent"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(met.ActorKeys.WithLabelValues("run_key_missing"))).To(BeZero())
		Expect(logs.String()).NotTo(ContainSubstring("agent's key"), "an actor with no run is not a fallback")
	})

	// The fallback of an actor bound to a run whose key the State does not hold: the request is served on
	// the agent's key and its record names no run, so the ledger attributes it to no run. The counter and a
	// warning that names the agent and the run make the fallback visible.
	It("serves an actor bound to a run without a key in the State on the agent's key, with no run in the record, and counts and logs it", func(ctx SpecContext) {
		close(release)
		agentKey := runKey("")
		cfg.Keys, cfg.RunKeys = []gateway.Key{agentKey}, []gateway.Key{runKey(runB)}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		actors.bind(runA)
		resp := post()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		Eventually(runs).Should(Equal(map[string]string{agentKey.ID: ""}))
		Expect(testutil.ToFloat64(met.ActorKeys.WithLabelValues("run_key_missing"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(met.ActorKeys.WithLabelValues("run"))).To(BeZero())
		line := logs.String()
		Expect(line).To(ContainSubstring("level=WARN"))
		Expect(line).To(ContainSubstring("agent=acme/helper"))
		Expect(line).To(ContainSubstring("run=" + runA))
		Expect(line).NotTo(ContainSubstring(agentKey.ID), "no key ID")
		Expect(line).NotTo(ContainSubstring(agentKey.Hash), "no key hash")
		Expect(line).NotTo(ContainSubstring(gateway.KeyPrefix), "no key material")
		Expect(line).NotTo(ContainSubstring(actorJWT), "no actor token")
	})
})
