// SPDX-License-Identifier: Apache-2.0

package usagewire

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/ledger"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/safego"
	"github.com/stateracloud/koinon/pricing"
)

// Attributes of an LLM request's record, in the OpenTelemetry GenAI names where there is one. The
// record carries no cost: koinon-gateway prices nothing, and the ledger prices each record with
// Koinon's prices (ADR 0132).
const (
	attrRequestModel = "gen_ai.request.model"
	attrInputTokens  = "gen_ai.usage.input_tokens"  //nolint:gosec // attribute name, not a credential
	attrOutputTokens = "gen_ai.usage.output_tokens" //nolint:gosec // attribute name, not a credential
)

// gatewayStatuses are the statuses a gateway sets itself, before it calls the provider (bad or
// missing key, model not allowed or unknown, request too large, its own budget or rate limit). A
// record without koinon.upstream cannot say who answered, so such a record with one of these
// statuses and no usage is taken as the gateway's and never charged.
var gatewayStatuses = map[int64]bool{401: true, 403: true, 404: true, 405: true, 413: true, 415: true, 429: true}

// LogsPath is the OTLP/HTTP logs path.
const LogsPath = "/v1/logs"

// maxBody bounds an export request: an export holds a batch of records of a few KiB each.
const maxBody = 16 << 20

// maxTimeMillis is the longest call time a record may carry: a day. A larger value is not a time of a call.
const maxTimeMillis = 24 * 60 * 60 * 1000

// Decode maps the charged LLM requests of an OTLP logs export to usage records. Records
// that are not charged requests (MCP calls, rejected requests, requests
// without usage) are skipped. Records that look charged but cannot be
// attributed are counted in rejected, with the first reason in reason.
func Decode(req *collogspb.ExportLogsServiceRequest) (entries []gateway.UsageRecord, rejected int64, reason string) {
	return decode(req, nil)
}

// decode is Decode that also reports each rejection's kind (one of the ledger.Reject* constants) to
// onReject, for the metrics.
func decode(req *collogspb.ExportLogsServiceRequest, onReject func(kind string)) (entries []gateway.UsageRecord, rejected int64, reason string) {
	reject := func(kind, msg string) {
		rejected++
		if reason == "" {
			reason = msg
		}
		if onReject != nil {
			onReject(kind)
		}
	}
	for _, rl := range req.GetResourceLogs() {
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				attrs := map[string]*commonpb.AnyValue{}
				for _, kv := range lr.GetAttributes() {
					attrs[kv.GetKey()] = kv.GetValue()
				}
				model := stringValue(attrs[attrRequestModel])
				// Usage in the koinon.* attributes (totals, see below), else the gen_ai
				// attributes.
				in, inOK := intValue(attrs[LogFieldInput])
				if !inOK {
					in, inOK = intValue(attrs[attrInputTokens])
				}
				out, outOK := intValue(attrs[LogFieldOutput])
				if !outOK {
					out, outOK = intValue(attrs[attrOutputTokens])
				}
				cacheRead, _ := intValue(attrs[LogFieldCacheRead])
				cacheWrite, _ := intValue(attrs[LogFieldCacheWrite])
				// The split is absent, not 0, when the gateway had none to log (#1464): the entry
				// then records it as unknown.
				reasoning, reasoningOK := intValue(attrs[LogFieldReasoning])
				// The wire carries totals (input includes cache reads and writes, output includes
				// reasoning); the usage record carries disjoint buckets (ADR 0097 decision 3), so the
				// parts leave the totals here, in the driver. Counts that do not add up clamp at zero.
				// A negative total is left alone so ledger.CheckRecord still rejects it.
				if inOK && in >= 0 {
					in = max(in-max(cacheRead, 0)-max(cacheWrite, 0), 0)
				}
				if outOK && reasoningOK && out >= 0 {
					out = max(out-max(reasoning, 0), 0)
				}
				status, statusOK := intValue(attrs[LogFieldStatus])
				// Usage is charged whatever the status.
				usage := inOK || outOK
				reqBytes, hasReqBytes := intValue(attrs[LogFieldRequestBytes])
				if model == "" {
					continue // not an LLM request (MCP, or refused before the model)
				}
				upstreamKnown := attrs[LogFieldUpstream] != nil
				upstream := boolValue(attrs[LogFieldUpstream])
				if !usage {
					switch {
					case statusOK && upstreamKnown && !upstream:
						continue // answered by the gateway itself (a refused key, its own budget): never reached the provider
					case statusOK && !upstreamKnown && gatewayStatuses[status]:
						continue // a record that cannot say who answered: these statuses are the gateway's
					case statusOK, hasReqBytes:
						// A 2xx without usage (an aborted stream, a provider that reports none), any
						// other non-2xx, or no status at all (the client disconnected before the
						// headers): the provider may have done and billed the work, so the usage
						// is estimated, marked usage_missing and flagged. The status test alone
						// cannot see a record without a status, so a record with the request
						// bytes (koinon-gateway always sends them) counts as such.
					default:
						continue // no usage, no status and no request bytes: not a charged request
					}
				}
				agent := stringValue(attrs[LogFieldAgent])
				if agent == "" {
					continue // unauthenticated: the gateway rejected it before the model
				}
				e := gateway.UsageRecord{
					RequestID:    stringValue(attrs[LogFieldRequest]),
					KeyID:        stringValue(attrs[LogFieldKey]),
					Run:          stringValue(attrs[LogFieldRun]),
					Model:        model,
					InputTokens:  in,
					OutputTokens: out,
					InputKnown:   inOK, OutputKnown: outOK,
					CacheReadTokens: cacheRead, CacheWriteTokens: cacheWrite,
					ReasoningTokens: reasoning, ReasoningKnown: reasoningOK,
					Status:        status,
					UpstreamKnown: upstreamKnown, Upstream: upstream,
					RequestBytes: -1, ResponseBytes: -1,
					Time: recordTime(lr.GetTimeUnixNano(), lr.GetObservedTimeUnixNano()),
				}
				e.MaxTokens, _ = intValue(attrs[LogFieldMaxTokens])
				if hasReqBytes && reqBytes >= 0 {
					e.RequestBytes = reqBytes
				}
				if id := stringValue(attrs[LogFieldResponseID]); len(id) <= 256 {
					e.ResponseID = id
				}
				// A tier is never dropped: one too long to be a name is priced as a tier the table does not know.
				e.ServiceTier = stringValue(attrs[LogFieldServiceTier])
				if len(e.ServiceTier) > pricing.MaxServiceTierLen {
					e.ServiceTier = pricing.UnknownServiceTier
				}
				e.Format = modelformat.OpenAI
				if f := stringValue(attrs[LogFieldFormat]); f != "" {
					e.Format = modelformat.Format(f)
				}
				e.Stream = boolValue(attrs[LogFieldStream])
				// A time that is not a positive count of milliseconds, or one over a day, is not recorded.
				if ms, ok := intValue(attrs[LogFieldDuration]); ok && ms > 0 && ms <= maxTimeMillis {
					e.Duration = time.Duration(ms) * time.Millisecond
				}
				if ms, ok := intValue(attrs[LogFieldTTFT]); ok && ms > 0 && ms <= maxTimeMillis {
					e.TTFT = time.Duration(ms) * time.Millisecond
				}
				e.Error = stringValue(attrs[LogFieldError])
				org, name, ok := strings.Cut(agent, "/")
				e.Agent = gateway.AgentRef{Org: org, Name: name}
				if !ok || e.Agent.Validate() != nil {
					reject(ledger.RejectInvalidAgent, fmt.Sprintf("invalid %s %q", LogFieldAgent, agent))
					continue
				}
				if kind, msg := ledger.CheckRecord(e); kind != "" {
					reject(kind, msg)
					continue
				}
				entries = append(entries, e)
			}
		}
	}
	return entries, rejected, reason
}

func recordTime(t, observed uint64) time.Time {
	for _, v := range []uint64{t, observed} {
		if v > 0 && v <= math.MaxInt64 {
			return time.Unix(0, int64(v)).UTC()
		}
	}
	return time.Now().UTC()
}

// boolValue reads a boolean attribute, or the strings "true" and "false" (CEL may log either).
func boolValue(v *commonpb.AnyValue) bool {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_BoolValue:
		return x.BoolValue
	case *commonpb.AnyValue_StringValue:
		return x.StringValue == "true"
	}
	return false
}

func stringValue(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	return v.GetStringValue()
}

func intValue(v *commonpb.AnyValue) (int64, bool) {
	switch x := v.GetValue().(type) {
	case *commonpb.AnyValue_IntValue:
		return x.IntValue, true
	case *commonpb.AnyValue_DoubleValue:
		if x.DoubleValue == math.Trunc(x.DoubleValue) && math.Abs(x.DoubleValue) < 1<<53 {
			return int64(x.DoubleValue), true
		}
	case *commonpb.AnyValue_StringValue:
		n, err := strconv.ParseInt(x.StringValue, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// Handler serves OTLP/HTTP log exports (protobuf, optionally gzip) at
// LogsPath and records them through in. koinon-gateway exports in protobuf only
// (Encode), so JSON is refused with 415.
//
// Responses follow the OTLP/HTTP spec: 200 with partial_success for records
// that could not be attributed (retrying would not help), 400 for an
// undecodable body, and 503 when the database is unavailable, which the
// exporter may retry; replays are recorded once.
// ingestTimeout bounds the ingest of one export, which runs on after its client has left.
const ingestTimeout = 2 * time.Minute

func Handler(in *ledger.Ingester, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+LogsPath, func(w http.ResponseWriter, r *http.Request) {
		ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct != "application/x-protobuf" {
			http.Error(w, "only application/x-protobuf is supported", http.StatusUnsupportedMediaType)
			return
		}
		body, err := readBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid ExportLogsServiceRequest", http.StatusBadRequest)
			return
		}
		entries, rejected, reason := decode(&req, in.Metrics.Reject)
		// The ingest runs to its end even if the client leaves (#1877): it is idempotent, and a batch the
		// client's timeout cut would cost the ledger its work again on the replay. ingestTimeout bounds it.
		ictx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), ingestTimeout)
		defer cancel()
		res, err := in.Ingest(ictx, entries)
		if err != nil {
			log.Error("spend ledger: ingest failed", "entries", len(entries), "err", err)
			w.Header().Set("Retry-After", "5")
			http.Error(w, "ingest failed", http.StatusServiceUnavailable)
			return
		}
		rejected += int64(res.Unattributed)
		if reason == "" && res.Unattributed > 0 {
			reason = "unknown org or agent"
		}
		if rejected > 0 {
			log.Warn("spend ledger: rejected access-log records", "rejected", rejected, "reason", reason)
		}
		resp := &collogspb.ExportLogsServiceResponse{}
		if rejected > 0 {
			resp.PartialSuccess = &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: rejected, ErrorMessage: reason}
		}
		out, err := proto.Marshal(resp)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(out)
	})
	return mux
}

func readBody(r *http.Request) ([]byte, error) {
	var src io.Reader = http.MaxBytesReader(nil, r.Body, maxBody)
	switch r.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
		zr, err := gzip.NewReader(src)
		if err != nil {
			return nil, fmt.Errorf("invalid gzip body: %w", err)
		}
		defer func() { _ = zr.Close() }()
		src = io.LimitReader(zr, maxBody+1)
	default:
		return nil, errors.New("unsupported Content-Encoding")
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if len(b) > maxBody {
		return nil, errors.New("body too large")
	}
	return b, nil
}

// Serve runs the OTLP receiver on addr until ctx ends. Each wrap wraps the whole handler, the
// first one outermost; koinon-api passes the bearer-token check (internal/otlpauth), which must
// cover every path of the listener.
func Serve(ctx context.Context, addr string, in *ledger.Ingester, log *slog.Logger, wrap ...func(http.Handler) http.Handler) error {
	if err := in.Validate(); err != nil {
		return err
	}
	h := Handler(in, log)
	for i := len(wrap) - 1; i >= 0; i-- {
		h = wrap[i](h)
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	safego.Go(ctx, log, "otlp-shutdown", func(context.Context) {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
