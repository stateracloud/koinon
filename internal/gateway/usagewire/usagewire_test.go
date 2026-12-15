// SPDX-License-Identifier: Apache-2.0

package usagewire_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/pricing"
)

func TestUsageWire(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "usagewire")
}

func record(id string) gateway.UsageRecord {
	return gateway.UsageRecord{
		RequestID: id, KeyID: "k1", Agent: gateway.AgentRef{Org: "acme", Name: "helper"},
		Run:  "0197a5c4-1d2e-7f00-8a00-000000000001",
		Time: time.Unix(1700000000, 0).UTC(), Model: "claude-test", Format: modelformat.Anthropic, Stream: true,
		Status: 200, UpstreamKnown: true, Upstream: true,
		InputTokens: 50, CacheReadTokens: 30, CacheWriteTokens: 20, InputKnown: true,
		OutputTokens: 15, ReasoningTokens: 25, ReasoningKnown: true, OutputKnown: true,
		MaxTokens: 64, RequestBytes: 300, ResponseBytes: -1, ResponseID: "gen-1",
	}
}

var _ = Describe("the usage record on the wire", func() {
	It("decodes to the record that was encoded, with the buckets disjoint", func() {
		in := []gateway.UsageRecord{record("r1")}
		out, rejected, _ := usagewire.Decode(usagewire.Encode(in))
		Expect(rejected).To(BeZero())
		Expect(out).To(Equal(in))
	})

	It("carries the service tier the provider reported", func() {
		in := record("r3")
		in.Format, in.ServiceTier = modelformat.Responses, "priority"
		out, rejected, _ := usagewire.Decode(usagewire.Encode([]gateway.UsageRecord{in}))
		Expect(rejected).To(BeZero())
		Expect(out).To(Equal([]gateway.UsageRecord{in}))
	})

	It("reads a service tier longer than any tier name as a tier the price table does not know", func() {
		in := record("r4")
		in.ServiceTier = strings.Repeat("t", 65)
		out, rejected, _ := usagewire.Decode(usagewire.Encode([]gateway.UsageRecord{in}))
		Expect(rejected).To(BeZero())
		Expect(out).To(HaveLen(1))
		Expect(out[0].ServiceTier).To(Equal(pricing.UnknownServiceTier))
	})

	// issue #1839: the record carries the time of the call and the time to its first token, in whole milliseconds.
	It("carries the duration and the time to the first token in milliseconds", func() {
		in := record("r5")
		in.Duration, in.TTFT = 5*time.Second, 2*time.Second
		attrs := map[string]int64{}
		for _, kv := range usagewire.Encode([]gateway.UsageRecord{in}).GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetAttributes() {
			attrs[kv.GetKey()] = kv.GetValue().GetIntValue()
		}
		Expect(attrs).To(HaveKeyWithValue("koinon.duration_ms", int64(5000)))
		Expect(attrs).To(HaveKeyWithValue("koinon.ttft_ms", int64(2000)))
		out, rejected, _ := usagewire.Decode(usagewire.Encode([]gateway.UsageRecord{in}))
		Expect(rejected).To(BeZero())
		Expect(out).To(Equal([]gateway.UsageRecord{in}))
	})

	It("rounds a time below a millisecond up, and sends no time that was not recorded", func() {
		in := record("r6")
		in.Duration = 300 * time.Microsecond
		enc := usagewire.Encode([]gateway.UsageRecord{in})
		keys := map[string]bool{}
		for _, kv := range enc.GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetAttributes() {
			keys[kv.GetKey()] = true
		}
		Expect(keys).To(HaveKey("koinon.duration_ms"))
		Expect(keys).NotTo(HaveKey("koinon.ttft_ms"))
		out, _, _ := usagewire.Decode(enc)
		Expect(out).To(HaveLen(1))
		Expect(out[0].Duration).To(Equal(time.Millisecond))
		Expect(out[0].TTFT).To(BeZero())
	})

	It("keeps a failed record without usage, so the ledger estimates it", func() {
		in := gateway.UsageRecord{
			RequestID: "r2", KeyID: "k1", Agent: gateway.AgentRef{Org: "acme", Name: "helper"},
			Time: time.Unix(1700000000, 0).UTC(), Model: "gpt-test", Format: modelformat.OpenAI, Stream: true,
			Status: 200, UpstreamKnown: true, Upstream: true, Error: "Upstream", RequestBytes: 80, ResponseBytes: -1,
		}
		out, rejected, _ := usagewire.Decode(usagewire.Encode([]gateway.UsageRecord{in}))
		Expect(rejected).To(BeZero())
		Expect(out).To(Equal([]gateway.UsageRecord{in}))
	})
})

var _ = Describe("the exporter", func() {
	It("posts batches to the receiver with the token, and keeps the records while it fails", func(ctx SpecContext) {
		var calls, fail atomic.Int64
		fail.Store(1)
		got := make(chan int, 10)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			Expect(r.URL.Path).To(Equal(usagewire.LogsPath))
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer koinon_test_not-a-real-token"))
			b, _ := io.ReadAll(r.Body)
			var req collogspb.ExportLogsServiceRequest
			Expect(proto.Unmarshal(b, &req)).To(Succeed())
			if fail.Load() == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			recs, _, _ := usagewire.Decode(&req)
			got <- len(recs)
		}))
		DeferCleanup(srv.Close)
		e := usagewire.NewExporter(usagewire.ExporterOptions{
			URL: srv.URL, Token: func() (string, error) { return "koinon_test_not-a-real-token", nil }, Interval: 20 * time.Millisecond,
		})
		rctx, stop := context.WithCancel(ctx)
		go e.Run(rctx, time.Second)
		e.Record(record("a"))
		e.Record(record("b"))
		Eventually(calls.Load).Should(BeNumerically(">=", 1))
		Expect(e.Queued()).To(Equal(2), "the receiver failed: the records stay")
		fail.Store(0)
		Eventually(got, 5*time.Second).Should(Receive(Equal(2)))
		Eventually(e.Queued).Should(BeZero())
		stop()
		Eventually(e.Done()).Should(BeClosed())
	}, SpecTimeout(20*time.Second))

	It("does not remove records it never sent when a full queue drops its head during a post", func(ctx SpecContext) {
		release := make(chan struct{})
		var posts atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if posts.Add(1) == 1 {
				<-release
			}
		}))
		DeferCleanup(srv.Close)
		e := usagewire.NewExporter(usagewire.ExporterOptions{
			URL: srv.URL, Token: func() (string, error) { return "x", nil }, MaxQueue: 4, BatchSize: 2, Interval: 10 * time.Millisecond,
		})
		for _, id := range []string{"a", "b", "c", "d"} {
			e.Record(record(id))
		}
		rctx, stop := context.WithCancel(ctx)
		go e.Run(rctx, time.Second)
		Eventually(posts.Load).Should(BeNumerically(">=", 1))
		// The batch (a, b) is in flight. Two more records push both out of the full queue.
		e.Record(record("e"))
		e.Record(record("f"))
		close(release)
		Eventually(e.Queued).Should(BeZero())
		Expect(posts.Load()).To(BeNumerically(">=", 2), "c, d, e and f were still sent")
		stop()
	}, SpecTimeout(20*time.Second))

	It("keeps more than one batch in flight, and sends each record once when one batch fails", func(ctx SpecContext) {
		var inFlight, most, posts atomic.Int64
		var mu sync.Mutex
		seen := map[string]int{}
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			b, _ := io.ReadAll(r.Body)
			var req collogspb.ExportLogsServiceRequest
			Expect(proto.Unmarshal(b, &req)).To(Succeed())
			recs, _, _ := usagewire.Decode(&req)
			if posts.Add(1) == 1 {
				<-release
				w.WriteHeader(http.StatusServiceUnavailable) // the first batch fails; it is sent again
				return
			}
			<-release
			mu.Lock()
			for _, rec := range recs {
				seen[rec.RequestID]++
			}
			mu.Unlock()
		}))
		DeferCleanup(srv.Close)
		e := usagewire.NewExporter(usagewire.ExporterOptions{
			URL: srv.URL, Token: func() (string, error) { return "x", nil }, BatchSize: 2, Interval: 10 * time.Millisecond,
		})
		ids := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		for _, id := range ids {
			e.Record(record(id))
		}
		rctx, stop := context.WithCancel(ctx)
		go e.Run(rctx, time.Second)
		Eventually(inFlight.Load).Should(BeNumerically(">=", 2), "the exporter does not wait for one batch before it sends the next")
		close(release)
		Eventually(e.Queued, 5*time.Second).Should(BeZero())
		mu.Lock()
		defer mu.Unlock()
		Expect(seen).To(HaveLen(len(ids)))
		for _, id := range ids {
			Expect(seen[id]).To(Equal(1), "record %s", id)
		}
		Expect(most.Load()).To(BeNumerically("<=", 4), "at most 4 batches are in flight by default")
		stop()
		Eventually(e.Done()).Should(BeClosed())
	}, SpecTimeout(20*time.Second))

	// #1878: a record still queued when the last flush at shutdown ends is lost, and a lost record is a lost
	// charge, so it counts as dropped.
	It("counts the records still queued after the flush limit at shutdown as dropped", func(ctx SpecContext) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select { // the receiver does not answer within the flush limit
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		DeferCleanup(srv.Close)
		e := usagewire.NewExporter(usagewire.ExporterOptions{
			URL: srv.URL, Token: func() (string, error) { return "x", nil }, Interval: time.Hour,
		})
		for _, id := range []string{"a", "b", "c"} {
			e.Record(record(id))
		}
		rctx, stop := context.WithCancel(ctx)
		go e.Run(rctx, 200*time.Millisecond)
		stop()
		Eventually(e.Done(), 5*time.Second).Should(BeClosed())
		Expect(e.Dropped()).To(Equal(int64(3)), "the records lost at shutdown are counted")
		Expect(e.Queued()).To(BeZero(), "a record is counted once: dropped, not also queued")
	}, SpecTimeout(20*time.Second))

	It("drops the oldest record of a full queue and counts it", func() {
		e := usagewire.NewExporter(usagewire.ExporterOptions{URL: "http://127.0.0.1:1", Token: func() (string, error) { return "x", nil }, MaxQueue: 2})
		for _, id := range []string{"a", "b", "c"} {
			e.Record(record(id))
		}
		Expect(e.Queued()).To(Equal(2))
		Expect(e.Dropped()).To(Equal(int64(1)))
	})
})
