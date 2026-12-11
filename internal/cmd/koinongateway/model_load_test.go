// SPDX-License-Identifier: Apache-2.0

//go:build load

package koinongateway

// The load suite of koinon-gateway, model path (issue 280, #1334). Same rules as load_test.go: the
// build tag "load", the Ginkgo label "load", `make load-gateway`. The upstream is the fake model server
// cmd/koinon-fakemodel with the load scripts of package loadtest, as a process of its own. The usage
// records the gateway exports reach the State server of this process, which counts them per key.

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/loadtest"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The price of the load model and the cost of one call: 1000 input tokens at $3 and 100 output tokens
// at $15 per million tokens = $0.003 + $0.0015.
const (
	loadInputPrice  = "3"
	loadOutputPrice = "15"
	loadCallCostUSD = 0.0045
)

// The budget limit: 3.5 calls. Within the bound, a key stops after ceil(3.5) = 4 calls plus the calls
// in flight when the 4th one is charged.
const (
	budgetLimitUSD   = "0.01575"
	budgetLimitCalls = 3.5
)

// usageCounter counts the usage records koinon-api receives, by key.
type usageCounter struct {
	mu   sync.Mutex
	recs map[string]int64 // records with the load scripts' usage
	odd  map[string]int64 // records with other usage
}

func (u *usageCounter) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != usagewire.LogsPath || r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		var req collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			http.Error(w, "decode", http.StatusBadRequest)
			return
		}
		recs, _, _ := usagewire.Decode(&req)
		u.mu.Lock()
		for _, rec := range recs {
			if rec.InputTokens == loadtest.CallInputTokens && rec.OutputTokens == loadtest.CallOutputTokens {
				u.recs[rec.KeyID]++
			} else {
				u.odd[rec.KeyID]++
			}
		}
		u.mu.Unlock()
	})
}

func (u *usageCounter) count(keyID string) (ok, odd int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.recs[keyID], u.odd[keyID]
}

// budgetCase is one run of the budget scenario: callers calls at once, spread over the keys of agents
// of one org, each key with the same limit (the ledger pushes an org's remainder to every key of the org).
type budgetCase struct {
	name    string
	agents  int
	callers int
}

func (b budgetCase) agent(i int) gateway.AgentRef {
	return gateway.AgentRef{Org: "acme", Name: fmt.Sprintf("%s-%d", b.name, i)}
}

func (b budgetCase) keyID(i int) string { return fmt.Sprintf("%s-%d", b.name, i) }

// The key is obviously fake, as the suite's other keys are.
func (b budgetCase) key(i int) string { return fakeKey + "-" + b.keyID(i) }

var _ = Describe("koinon-gateway under load, model path", Label("load"), Ordered, func() {
	const driver = "koinon-gateway"
	var (
		fake    *loadtest.FakeModel
		usage   *usageCounter
		apiURL  string
		tokenFn string
		results []loadtest.Result
		cases   []budgetCase
		store   *memStore
		state   gateway.State
	)
	// The restart spec's key: one agent, one caller.
	restart := budgetCase{name: "restart", agents: 1, callers: 1}
	agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}

	replica := func(shutdownDelay time.Duration) (base string, term func(), done <-chan error) {
		cfg := loadConfig(apiURL, tokenFn)
		// A model-only pod: the MCP drain minimum does not apply, and the drain is long enough for a stream.
		// One copy at a time serves the model path, so it enforces the whole limit (#1778).
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies, cfg.drain, cfg.shutdownDelay = true, false, 1, 20*time.Second, shutdownDelay
		term, done = startReplica(cfg)
		return "http://" + cfg.listenAddr + "/v1", term, done
	}

	BeforeAll(func(ctx SpecContext) {
		var err error
		fake, err = loadtest.StartFakeModel(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(fake.Stop)

		for _, n := range loadtest.Levels() {
			cases = append(cases, budgetCase{name: fmt.Sprintf("agent-%d", n), agents: 1, callers: n})
		}
		// An org budget: the ledger pushes the org's remainder to each of its keys (ledger.AgentLimit).
		cases = append(cases, budgetCase{name: "org-64", agents: 4, callers: 64})

		price := &gateway.Price{Input: loadInputPrice, Output: loadOutputPrice}
		var models []gateway.Model
		for _, m := range []string{loadtest.ModelChat, loadtest.ModelStream, loadtest.ModelDrain, loadtest.ModelSlow} {
			models = append(models, gateway.Model{Name: m, Format: modelformat.OpenAI, Price: price})
		}
		st := gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: "acme", Name: "fake", Type: "custom", BaseURL: fake.BaseURL(), Models: models,
			}}},
		}
		// No window: a window edge inside the run would reset the counter. The window plays no part in
		// a run of seconds.
		limit := gateway.USDLimit(money.MustParse(budgetLimitUSD), 0, "load-1")
		for _, c := range append(cases, restart) {
			for i := range c.agents {
				st.Keys = append(st.Keys, gateway.Key{ID: c.keyID(i), Agent: c.agent(i), Hash: gateway.HashKey(c.key(i))})
				st.SetLimit(c.agent(i), &limit)
			}
		}
		state = st
		u := staterev.Snapshot(st)
		u.Revision = 1
		usage = &usageCounter{recs: map[string]int64{}, odd: map[string]int64{}}
		store = &memStore{cur: u}
		apiURL = stateAPI(store, usage.handler()).URL
		tokenFn = writeToken()
	}, NodeTimeout(3*time.Minute))

	AfterAll(func() { Expect(loadtest.Save(results)).To(Succeed()) })

	It("serves sustained concurrent model calls", func(ctx SpecContext) {
		base, _, _ := replica(time.Second)
		ep := loadtest.ModelEndpoint{Driver: driver, BaseURL: base, Key: fakeKey}
		for _, conc := range loadtest.Levels() {
			res, err := ep.ChatCalls(ctx, conc, 2*time.Second, loadtest.Duration())
			Expect(err).NotTo(HaveOccurred())
			results = append(results, res)
			Expect(res.Calls).To(BeNumerically(">", 0), "calls are served at %d callers", conc)
			Expect(res.Errors).To(BeZero(), "the model path drops no call at %d callers: %v", conc, res.ErrorKinds)
		}
	}, SpecTimeout(30*time.Minute))

	It("holds long streams open and forwards every event", func(ctx SpecContext) {
		base, _, _ := replica(time.Second)
		ep := loadtest.ModelEndpoint{Driver: driver, BaseURL: base, Key: fakeKey}
		res, err := ep.Streams(ctx, 64, loadtest.Duration()+10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		results = append(results, res)
		Expect(res.Errors).To(BeZero(), "no stream fails")
		Expect(res.Notes["eventsReceived"]).To(Equal(res.Notes["eventsExpected"]), "the gateway forwards every event of every stream")
	}, SpecTimeout(10*time.Minute))

	It("drains: serves for the shutdown delay after SIGTERM, lets streams in flight finish and exports their usage", func(ctx SpecContext) {
		const shutdownDelay = 2 * time.Second
		const termAt = 4 * time.Second
		// k1 is shared with the other specs: count the records from here.
		before, _ := usage.count("k1")
		base, term, done := replica(shutdownDelay)
		ep := loadtest.ModelEndpoint{Driver: driver, BaseURL: base, Key: fakeKey}
		// Streams of about 2.75 s each, so many are in flight when the drain starts.
		res, err := ep.Custom(ctx, loadtest.Spec{
			Name: "drain after SIGTERM (stream 12x250ms)", Concurrency: 32, Duration: 10 * time.Second,
			NewWorker: func(context.Context, int) (loadtest.Worker, error) {
				return ep.NewModelWorker(loadtest.ModelCall{Model: loadtest.ModelDrain, Stream: true}), nil
			},
			DuringAfter: termAt,
			During:      func(context.Context) error { term(); return nil },
		})
		Expect(err).NotTo(HaveOccurred())
		results = append(results, res)
		Eventually(done, racescale.D(60*time.Second)).Should(Receive(BeNil()), "run returns without an error")
		Expect(res.Errors).To(BeNumerically(">", 0), "the replica refuses calls at the end of the run")
		// The drain starts at termAt+shutdownDelay. A call that started before it and failed was cut,
		// or refused while the gateway still had to serve. 100 ms covers the start of a call on loopback.
		Expect(res.FirstError).To(BeNumerically(">=", termAt+shutdownDelay-100*time.Millisecond),
			"no call that started before the drain fails")
		// Every stream that finished, during the drain too, has its usage record at koinon-api: the
		// exporter flushes after the listener closes. A lost record is a lost charge.
		got, _ := usage.count("k1")
		Expect(got-before).To(Equal(res.Calls), "one usage record per served call")
	}, SpecTimeout(10*time.Minute))

	It("stops a key near its budget: the overshoot stays within one response per call in flight", func(ctx SpecContext) {
		base, _, _ := replica(time.Second)
		for _, c := range cases {
			served := make([]int64, c.agents) // successful calls per key of the case
			var mu sync.Mutex
			eps := make([]loadtest.ModelEndpoint, c.agents)
			for i := range eps {
				eps[i] = loadtest.ModelEndpoint{Driver: driver, BaseURL: base, Key: c.key(i)}
			}
			var other error
			res, err := eps[0].Custom(ctx, loadtest.Spec{
				Name: "budget " + c.name, Concurrency: c.callers, Duration: 3 * time.Second,
				NewWorker: func(_ context.Context, w int) (loadtest.Worker, error) {
					i := w % c.agents
					return loadtest.Worker{Op: func(ctx context.Context) error {
						_, err := eps[i].Do(ctx, loadtest.ModelCall{Model: loadtest.ModelSlow})
						mu.Lock()
						defer mu.Unlock()
						switch {
						case err == nil:
							served[i]++
						case !loadtest.IsBudgetRefusal(err) && other == nil:
							other = err
						}
						return err
					}}, nil
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(other).NotTo(HaveOccurred(), "every failed call is a budget refusal")

			// The bound (gateway.Limit, ADR 0097 decision 5): a key is refused once its counter reached
			// the limit, and a call is charged when it ends. So a key serves the ceil(limit) calls that
			// reach the limit, plus at most the calls of its other callers in flight at that moment.
			var total, bound int64
			for i := range c.agents {
				callers := int64(c.callers / c.agents)
				if i < c.callers%c.agents {
					callers++
				}
				keyBound := int64(math.Ceil(budgetLimitCalls)) + callers - 1
				Expect(served[i]).To(BeNumerically(">=", int64(math.Ceil(budgetLimitCalls))), "key %d spends its limit", i)
				Expect(served[i]).To(BeNumerically("<=", keyBound), "key %d stays within the bound", i)
				total += served[i]
				bound += keyBound
				// The spend the ledger sees: one usage record per served call, each at the call's cost.
				Eventually(func() int64 { n, _ := usage.count(c.keyID(i)); return n }, racescale.D(15*time.Second), 100*time.Millisecond).
					Should(Equal(served[i]), "key %d: one usage record per served call", i)
				_, odd := usage.count(c.keyID(i))
				Expect(odd).To(BeZero(), "key %d: every record has the script's usage", i)
			}
			// The limit is one remainder: an agent's, or an org's that every key of the org got. The calls
			// past the limit are those after the ceil(limit) calls that reach it.
			res.Notes = map[string]float64{
				"limitCalls": budgetLimitCalls, "limitUSD": budgetLimitCalls * loadCallCostUSD,
				"servedCalls": float64(total), "boundCalls": float64(bound),
				"overshootCalls": float64(total) - math.Ceil(budgetLimitCalls),
				"spendUSD":       float64(total) * loadCallCostUSD,
			}
			results = append(results, res)
		}
	}, SpecTimeout(10*time.Minute))
	// A replica restart (issue 280). The gateway's spend counters are in memory (budget.go): a new replica
	// starts them at zero, and the spend carries over through the ledger, which pushes the limit net of the
	// recorded spend under a new generation (ledger.AgentLimit). The ledger is played here by the test.
	It("restarts: a new replica serves the same keys, and the ledger's net amount carries the spend over", func(ctx SpecContext) {
		ep := func(base string) loadtest.ModelEndpoint {
			return loadtest.ModelEndpoint{Driver: driver, BaseURL: base, Key: restart.key(0)}
		}
		// served makes calls in a row until the budget stops the key, and returns how many were served.
		served := func(e loadtest.ModelEndpoint) (n int64) {
			for range 10 {
				_, err := e.Do(ctx, loadtest.ModelCall{Model: loadtest.ModelChat})
				if loadtest.IsBudgetRefusal(err) {
					return n
				}
				Expect(err).NotTo(HaveOccurred())
				n++
			}
			return n
		}
		baseA, term, done := replica(50 * time.Millisecond)
		Expect(served(ep(baseA))).To(Equal(int64(math.Ceil(budgetLimitCalls))), "replica A stops the key after the calls that reach the limit")
		term()
		Eventually(done, racescale.D(60*time.Second)).Should(Receive(BeNil()), "replica A stops")
		Eventually(func() int64 { n, _ := usage.count(restart.keyID(0)); return n }, racescale.D(15*time.Second), 100*time.Millisecond).
			Should(Equal(int64(math.Ceil(budgetLimitCalls))), "koinon-api has the spend of replica A")

		// Replica B starts on the same config (revision 1). Its counter starts at zero, so it serves the key
		// again although A spent the limit: the restart window of budget.go.
		baseB, _, _ := replica(time.Second)
		_, err := loadtest.ModelEndpoint{BaseURL: baseB, Key: fakeKey}.Do(ctx, loadtest.ModelCall{Model: loadtest.ModelChat})
		Expect(err).NotTo(HaveOccurred(), "replica B serves a key without a limit")
		_, err = ep(baseB).Do(ctx, loadtest.ModelCall{Model: loadtest.ModelChat})
		Expect(err).NotTo(HaveOccurred(), "replica B serves the key again: its counter started at zero")

		// The ledger's next pass, while B runs: the limit net of the 4 recorded calls ($0.018 > $0.01575,
		// so 0), under a new generation. The State stays at this revision: this is the last spec.
		spent := money.MustParse(fmt.Sprintf("%.4f", math.Ceil(budgetLimitCalls)*loadCallCostUSD))
		net := gateway.USDLimit(money.MustParse(budgetLimitUSD).SubFloor(spent), 0, "load-2")
		state.SetLimit(restart.agent(0), &net)
		u := staterev.Snapshot(state)
		u.Revision = 2
		store.mu.Lock()
		store.cur = u
		store.mu.Unlock()
		// Only B is up, so an ack of revision 2 is B's. Waiting on it spends no call.
		Eventually(store.acked, racescale.D(15*time.Second), 50*time.Millisecond).Should(ContainElement(int64(2)), "replica B applies the push")
		Expect(served(ep(baseB))).To(BeZero(), "replica B refuses the key after the push: its spend carried over")
	}, SpecTimeout(5*time.Minute))
})
