// SPDX-License-Identifier: Apache-2.0

package modelcheck_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelcheck"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// clock is the gateway's clock and timers: it moves only when a spec moves it, and a move runs the timers that
// are due.
type clock struct {
	mu     sync.Mutex
	t      time.Time
	timers map[int]timer
	next   int
}

type timer struct {
	at time.Time
	f  func()
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) afterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.next
	c.next++
	c.timers[id] = timer{at: c.t.Add(d), f: f}
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.timers[id]
		delete(c.timers, id)
		return ok
	}
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var due []func()
	for id, tm := range c.timers {
		if !tm.at.After(c.t) {
			due = append(due, tm.f)
			delete(c.timers, id)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// The gateway's circuit breaker counts a call with no response head within 30 s as a provider failure (ADR 0097,
// amendment of 2026-12-13). The check streams on every route, so the gateway sees the head at once, and a slow
// model does not count against its provider (#1889).
var _ = Describe("GatewayChat through the gateway's circuit breaker", func() {
	DescribeTable("passes for a model that writes for longer than the head time limit, and opens no breaker",
		func(ctx SpecContext, format modelformat.Format) {
			clk := &clock{t: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC), timers: map[int]timer{}}
			reg := prometheus.NewRegistry()
			slow := fakemodel.Script{Model: "m", Faults: fakemodel.Faults{HoldAfterHead: true}, Turns: []fakemodel.Turn{{Text: modelcheck.Line}}}
			fake, err := fakemodel.New(slow)
			Expect(err).NotTo(HaveOccurred())
			up := httptest.NewServer(fake)
			DeferCleanup(up.Close)

			gw := modelgateway.New(modelgateway.Options{Now: clk.now, AfterFunc: clk.afterFunc, Metrics: modelgateway.NewMetrics(reg)})
			mux := http.NewServeMux()
			for _, p := range gateway.RoutePaths() {
				mux.Handle(p, gw.Handler())
			}
			srv := httptest.NewServer(mux)
			DeferCleanup(srv.Close)
			k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
			Expect(err).NotTo(HaveOccurred())
			_, err = gw.ApplyModel(ctx, gateway.ModelConfig{
				Keys: []gateway.Key{k.Key},
				Providers: []gateway.Provider{{
					Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1",
					Models: []gateway.Model{{Name: "m", Format: format, Price: &gateway.Price{Input: "1", Output: "1"}}},
				}},
			})
			Expect(err).NotTo(HaveOccurred())
			chat := modelcheck.GatewayChat{URL: srv.URL, Keys: key(k.Material)}

			// The breaker opens after 5 provider failures in a row: 5 slow checks would open it if each counted.
			for i := range 5 {
				got := make(chan string, 1)
				go func() {
					defer GinkgoRecover()
					reply, err := chat.Complete(context.WithoutCancel(ctx), pgtype.UUID{}, "m", format, modelcheck.Prompt)
					Expect(err).NotTo(HaveOccurred(), "check %d: %v", i+1, err)
					got <- reply
				}()
				Eventually(func() int { return fake.Waiting("m") }).Should(Equal(1), "check %d reaches the model", i+1)
				clk.add(31 * time.Second) // past the head time limit, while the model still writes
				Expect(fake.Release("m", 1)).To(Succeed())
				Eventually(got).Should(Receive(Equal(modelcheck.Line)), "check %d", i+1)
			}

			Expect(fake.Register(fakemodel.Script{Model: "m", Turns: slow.Turns})).To(Succeed())
			reply, err := chat.Complete(ctx, pgtype.UUID{}, "m", format, modelcheck.Prompt)
			Expect(err).NotTo(HaveOccurred(), "the breaker is closed: the sixth check reaches the model")
			Expect(reply).To(Equal(modelcheck.Line))
			Expect(fake.Requests()).To(HaveLen(6))
			Expect(breakerOpens(reg)).To(BeZero())
		},
		Entry("chat completions", modelformat.OpenAI),
		Entry("Messages", modelformat.Anthropic),
		Entry("Responses", modelformat.Responses),
	)
})

// breakerOpens is the sum of koinon_gateway_model_breaker_opens_total over its labels.
func breakerOpens(reg *prometheus.Registry) float64 {
	families, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	var n float64
	for _, f := range families {
		if f.GetName() != "koinon_gateway_model_breaker_opens_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			n += m.GetCounter().GetValue()
		}
	}
	return n
}
