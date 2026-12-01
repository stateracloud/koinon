// SPDX-License-Identifier: Apache-2.0

package usagewire_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/ledger"
	"github.com/stateracloud/koinon/internal/modelformat"
)

const fixtureAgent = "019a0000-0000-7000-8000-000000000001"

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func num(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func export(records ...*logspb.LogRecord) *collogspb.ExportLogsServiceRequest {
	return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		ScopeLogs: []*logspb.ScopeLogs{{LogRecords: records}},
	}}}
}

func llmRecord(attrs ...*commonpb.KeyValue) *logspb.LogRecord {
	base := []*commonpb.KeyValue{
		str("gen_ai.request.model", "fake/model"),
		num("gen_ai.usage.input_tokens", 5), num("gen_ai.usage.output_tokens", 7),
		str("agw.ai.usage.cost.total", "0.0012"),
		str(usagewire.LogFieldAgent, "acme/"+fixtureAgent), str(usagewire.LogFieldKey, "k-aaaaaaaaaaaa"),
		str(usagewire.LogFieldRequest, "6a0d1c58-7f7e-4b43-8d59-6f0a3c1f9a11"),
	}
	byKey := map[string]int{}
	for i, kv := range base {
		byKey[kv.GetKey()] = i
	}
	for _, kv := range attrs {
		if i, ok := byKey[kv.GetKey()]; ok {
			base[i] = kv
		} else {
			base = append(base, kv)
		}
	}
	return &logspb.LogRecord{ObservedTimeUnixNano: uint64(time.Date(2026, 10, 22, 3, 0, 0, 0, time.UTC).UnixNano()), Attributes: base}
}

var _ = Describe("Decode", func() {
	It("rejects charged records it cannot attribute and skips the rest", func() {
		entries, rejected, reason := usagewire.Decode(export(
			llmRecord(),
			llmRecord(str(usagewire.LogFieldRequest, "")),
			llmRecord(str(usagewire.LogFieldAgent, "no-slash")),
			llmRecord(str("agw.ai.usage.cost.total", "-1")),
			llmRecord(str(usagewire.LogFieldAgent, "")), // unauthenticated: skipped
			&logspb.LogRecord{Attributes: []*commonpb.KeyValue{str("http.path", "/mcp")}},
		))
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].CostUSD).To(Equal("0.0012"))
		Expect(entries[0].Time).To(Equal(time.Date(2026, 10, 22, 3, 0, 0, 0, time.UTC)))
		Expect(rejected).To(Equal(int64(3)))
		Expect(reason).To(ContainSubstring("request ID"))
	})

	It("drops the reload probe's records, even ones that look charged", func() {
		entries, rejected, reason := usagewire.Decode(export(
			llmRecord(str(usagewire.LogFieldKey, gateway.ReloadProbeKeyName)),
			llmRecord(str(usagewire.LogFieldKey, gateway.ReloadProbeKeyName), str(usagewire.LogFieldRequest, "")),
			llmRecord(),
		))
		Expect(rejected).To(BeZero(), reason)
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].KeyID).To(Equal("k-aaaaaaaaaaaa"))
	})

	It("charges usage whatever the status, skips only gateway refusals, and estimates the rest", func() {
		strip := func(r *logspb.LogRecord, keys ...string) *logspb.LogRecord {
			r.Attributes = withoutAttrs(r.Attributes, keys...)
			return r
		}
		noUsage := []string{"gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "agw.ai.usage.cost.total"}
		withZeroCost := func(r *logspb.LogRecord) *logspb.LogRecord {
			r.Attributes = append(withoutAttrs(r.Attributes, "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "agw.ai.usage.cost.total"), str("agw.ai.usage.cost.total", "0"))
			return r
		}
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }
		entries, rejected, reason := usagewire.Decode(export(
			// charged: usage under a 500 (an upstream that failed after working)
			llmRecord(num(usagewire.LogFieldStatus, 500), id("r-500-usage")),
			// skipped: the gateway's own 429 and a 401, zero cost, no usage
			withZeroCost(llmRecord(num(usagewire.LogFieldStatus, 429), id("r-429"))),
			withZeroCost(llmRecord(num(usagewire.LogFieldStatus, 401), id("r-401"))),
			// estimated: an upstream 400 with a zero cost, a 2xx without usage, and a record
			// without a status (the client left before the headers)
			withZeroCost(llmRecord(num(usagewire.LogFieldStatus, 400), num(usagewire.LogFieldRequestBytes, 10), id("r-400"))),
			strip(llmRecord(num(usagewire.LogFieldStatus, 200), num(usagewire.LogFieldMaxTokens, 4000), num(usagewire.LogFieldRequestBytes, 900), id("r-200")), noUsage...),
			strip(llmRecord(num(usagewire.LogFieldRequestBytes, 71), id("r-gone")), noUsage...),
			// an older config's record without usage or status stays uncharged
			strip(llmRecord(id("r-old")), noUsage...),
		))
		Expect(rejected).To(BeZero(), reason)
		got := map[string]ledger.Entry{}
		for _, e := range entries {
			got[e.RequestID] = e
		}
		Expect(got).To(HaveLen(4))
		Expect(got["r-500-usage"].InputKnown).To(BeTrue())
		for _, id := range []string{"r-400", "r-200", "r-gone"} {
			Expect(got[id].InputKnown || got[id].OutputKnown).To(BeFalse(), id)
		}
		Expect(got["r-200"].MaxTokens).To(Equal(int64(4000)))
		Expect(got["r-200"].RequestBytes).To(Equal(int64(900)))
	})

	Describe("who answered a request without usage (koinon.upstream, ADR 0056 amendment 2026-10-29)", func() {
		boolean := func(k string, v bool) *commonpb.KeyValue {
			return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}}}
		}
		noUsage := func(r *logspb.LogRecord) *logspb.LogRecord {
			r.Attributes = append(withoutAttrs(r.Attributes, "gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "agw.ai.usage.cost.total"), str("agw.ai.usage.cost.total", "0"))
			return r
		}
		decode := func(recs ...*logspb.LogRecord) map[string]ledger.Entry {
			GinkgoHelper()
			entries, rejected, reason := usagewire.Decode(export(recs...))
			Expect(rejected).To(BeZero(), reason)
			got := map[string]ledger.Entry{}
			for _, e := range entries {
				got[e.RequestID] = e
			}
			return got
		}
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }

		It("keeps a status the provider answered, even one the gateway also uses", func() {
			got := decode(
				noUsage(llmRecord(id("up-403"), num(usagewire.LogFieldStatus, 403), boolean(usagewire.LogFieldUpstream, true))),
				noUsage(llmRecord(id("up-401"), num(usagewire.LogFieldStatus, 401), boolean(usagewire.LogFieldUpstream, true))),
				noUsage(llmRecord(id("up-400"), num(usagewire.LogFieldStatus, 400), boolean(usagewire.LogFieldUpstream, true), num(usagewire.LogFieldRequestBytes, 10))),
			)
			Expect(got).To(HaveLen(3))
			Expect(got["up-403"]).To(And(HaveField("Upstream", true), HaveField("UpstreamKnown", true), HaveField("Status", int64(403))))
		})

		It("skips a status the gateway made itself", func() {
			got := decode(
				noUsage(llmRecord(id("gw-403"), num(usagewire.LogFieldStatus, 403), boolean(usagewire.LogFieldUpstream, false))),
				noUsage(llmRecord(id("gw-429"), num(usagewire.LogFieldStatus, 429), boolean(usagewire.LogFieldUpstream, false))),
				// a gateway 400 (an unparsable body) never reached the provider: it is not charged
				noUsage(llmRecord(id("gw-400"), num(usagewire.LogFieldStatus, 400), boolean(usagewire.LogFieldUpstream, false), num(usagewire.LogFieldRequestBytes, 10))),
			)
			Expect(got).To(BeEmpty())
		})

		It("reads a record from a config that does not say as before: the gateway's statuses are skipped, the rest estimated", func() {
			got := decode(
				noUsage(llmRecord(id("old-403"), num(usagewire.LogFieldStatus, 403))),
				noUsage(llmRecord(id("old-400"), num(usagewire.LogFieldStatus, 400), num(usagewire.LogFieldRequestBytes, 10))),
			)
			Expect(got).To(HaveLen(1))
			Expect(got["old-400"].UpstreamKnown).To(BeFalse())
		})
	})

	It("reads the format, stream and error fields, with an absent one as OpenAI, unstreamed, no error", func() {
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }
		streamed := &commonpb.KeyValue{Key: usagewire.LogFieldStream, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: true}}}
		entries, rejected, reason := usagewire.Decode(export(
			llmRecord(id("r-cut"), str(usagewire.LogFieldFormat, string(modelformat.Anthropic)), streamed, str(usagewire.LogFieldError, "Upstream")),
			llmRecord(id("r-plain")),
		))
		Expect(rejected).To(BeZero(), reason)
		got := map[string]ledger.Entry{}
		for _, e := range entries {
			got[e.RequestID] = e
		}
		Expect(got["r-cut"]).To(And(HaveField("Format", modelformat.Anthropic), HaveField("Stream", true), HaveField("Error", "Upstream")))
		Expect(got["r-plain"]).To(And(HaveField("Format", modelformat.OpenAI), HaveField("Stream", false), HaveField("Error", "")))
	})

	// agentgateway v1.7.0's Messages path sets no reasoning count, so the record carries no
	// koinon.reasoning (a failed log expression is left out); the output count then stays the
	// whole output, the thinking included (#78); with the split, the record's output is without it.
	It("records the thinking split as known only when the gateway logged it, 0 included", func() {
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }
		entries, rejected, reason := usagewire.Decode(export(
			llmRecord(id("r-messages"), str(usagewire.LogFieldFormat, string(modelformat.Anthropic)), num(usagewire.LogFieldOutput, 900)),
			llmRecord(id("r-zero"), num(usagewire.LogFieldReasoning, 0)),
			llmRecord(id("r-split"), num(usagewire.LogFieldOutput, 900), num(usagewire.LogFieldReasoning, 600)),
		))
		Expect(rejected).To(BeZero(), reason)
		got := map[string]ledger.Entry{}
		for _, e := range entries {
			got[e.RequestID] = e
		}
		Expect(got["r-messages"]).To(And(HaveField("ReasoningKnown", false), HaveField("ReasoningTokens", int64(0)), HaveField("OutputTokens", int64(900))))
		Expect(got["r-zero"]).To(And(HaveField("ReasoningKnown", true), HaveField("ReasoningTokens", int64(0))))
		Expect(got["r-split"]).To(And(HaveField("ReasoningKnown", true), HaveField("ReasoningTokens", int64(600)), HaveField("OutputTokens", int64(300))))
	})

	// ADR 0097 decision 3: agentgateway logs totals, the usage record carries disjoint buckets.
	It("maps the totals to disjoint buckets", func() {
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }
		entries, rejected, reason := usagewire.Decode(export(
			llmRecord(id("r-all"), num(usagewire.LogFieldInput, 100), num(usagewire.LogFieldCacheRead, 30),
				num(usagewire.LogFieldCacheWrite, 20), num(usagewire.LogFieldOutput, 40), num(usagewire.LogFieldReasoning, 25)),
			// Parts that exceed their total clamp at zero instead of going negative.
			llmRecord(id("r-over"), num(usagewire.LogFieldInput, 10), num(usagewire.LogFieldCacheRead, 30),
				num(usagewire.LogFieldOutput, 5), num(usagewire.LogFieldReasoning, 25)),
		))
		Expect(rejected).To(BeZero(), reason)
		got := map[string]ledger.Entry{}
		for _, e := range entries {
			got[e.RequestID] = e
		}
		Expect(got["r-all"]).To(And(
			HaveField("InputTokens", int64(50)), HaveField("CacheReadTokens", int64(30)), HaveField("CacheWriteTokens", int64(20)),
			HaveField("OutputTokens", int64(15)), HaveField("ReasoningTokens", int64(25))))
		Expect(got["r-over"]).To(And(HaveField("InputTokens", int64(0)), HaveField("OutputTokens", int64(0))))
	})

	It("still rejects a negative total instead of clamping it to zero", func() {
		id := func(n string) *commonpb.KeyValue { return str(usagewire.LogFieldRequest, n) }
		entries, rejected, _ := usagewire.Decode(export(
			llmRecord(id("r-neg-in"), num(usagewire.LogFieldInput, -5), num(usagewire.LogFieldCacheRead, 3)),
			llmRecord(id("r-neg-out"), num(usagewire.LogFieldOutput, -5), num(usagewire.LogFieldReasoning, 3)),
		))
		Expect(entries).To(BeEmpty())
		Expect(rejected).To(Equal(int64(2)))
	})

	It("accepts numeric costs and tokens", func() {
		rec := llmRecord(&commonpb.KeyValue{
			Key:   "agw.ai.usage.cost.total",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 0.25}},
		},
			str("gen_ai.usage.input_tokens", "12"))
		entries, rejected, _ := usagewire.Decode(export(rec))
		Expect(rejected).To(BeZero())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].CostUSD).To(Equal("0.25"))
		Expect(entries[0].InputTokens).To(Equal(int64(12)))
	})
})

var _ = Describe("Handler protocol", func() {
	var srv *httptest.Server

	BeforeEach(func() {
		// No database: these specs never reach a record that would be written.
		srv = httptest.NewServer(usagewire.Handler(&ledger.Ingester{}, slog.New(slog.NewTextHandler(io.Discard, nil))))
		DeferCleanup(srv.Close)
	})

	post := func(ctx context.Context, body []byte, contentType string) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+usagewire.LogsPath, bytes.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", contentType)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		return resp
	}

	It("refuses JSON with 415 and garbage with 400", func(ctx SpecContext) {
		Expect(post(ctx, []byte("{}"), "application/json").StatusCode).To(Equal(http.StatusUnsupportedMediaType))
		Expect(post(ctx, []byte{0xff, 0xff, 0xff}, "application/x-protobuf").StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("answers 200 with a partial success for records it cannot attribute, without touching a database", func(ctx SpecContext) {
		// A record with no request ID is rejected by the decoder before the ledger sees it.
		body, err := proto.Marshal(export(llmRecord(str(usagewire.LogFieldRequest, ""))))
		Expect(err).NotTo(HaveOccurred())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+usagewire.LogsPath, bytes.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/x-protobuf")
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		var out collogspb.ExportLogsServiceResponse
		Expect(proto.Unmarshal(b, &out)).To(Succeed())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(out.GetPartialSuccess().GetRejectedLogRecords()).To(Equal(int64(1)))
	})
})

func withoutAttrs(in []*commonpb.KeyValue, keys ...string) []*commonpb.KeyValue {
	var out []*commonpb.KeyValue
	for _, kv := range in {
		if !slices.Contains(keys, kv.GetKey()) {
			out = append(out, kv)
		}
	}
	return out
}
