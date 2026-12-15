// SPDX-License-Identifier: Apache-2.0

// Package usagewire is the wire of the usage record (ADR 0097 decision 3). The spend ledger reads usage
// records from OTLP logs exports: koinon-gateway's model path (package modelgateway) encodes its records
// into the attributes of fields.go and exports them, and koinon-api's receiver ([Serve], [Decode]) maps
// them back to [gateway.UsageRecord]s. The ledger imports none of it.
package usagewire

import (
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"github.com/stateracloud/koinon/internal/gateway"
)

// scopeName names the instrumentation scope of the exported records.
const scopeName = "koinon-gateway"

// Encode returns the OTLP logs export of records. The receiver (Decode) maps it back to
// the same records: the encoder adds the cache and reasoning parts to the totals the receiver's
// attributes carry (the wire carries totals), and the receiver subtracts them again, so the
// record's buckets stay disjoint end to end.
func Encode(records []gateway.UsageRecord) *collogspb.ExportLogsServiceRequest {
	lrs := make([]*logspb.LogRecord, 0, len(records))
	for _, r := range records {
		lrs = append(lrs, logRecord(r))
	}
	return &collogspb.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: []*commonpb.KeyValue{str("service.name", scopeName)}},
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &commonpb.InstrumentationScope{Name: scopeName}, LogRecords: lrs}},
	}}}
}

func logRecord(r gateway.UsageRecord) *logspb.LogRecord {
	at := r.Time
	if at.IsZero() {
		at = time.Now()
	}
	attrs := []*commonpb.KeyValue{
		str(LogFieldKey, r.KeyID),
		str(LogFieldAgent, r.Agent.String()),
		str(LogFieldRequest, r.RequestID),
		str(attrRequestModel, r.Model),
		str(LogFieldFormat, string(r.Format)),
		boolean(LogFieldStream, r.Stream),
	}
	if r.Run != "" {
		attrs = append(attrs, str(LogFieldRun, r.Run))
	}
	if r.Status > 0 {
		attrs = append(attrs, integer(LogFieldStatus, r.Status))
	}
	if r.UpstreamKnown {
		attrs = append(attrs, boolean(LogFieldUpstream, r.Upstream))
	}
	if r.Error != "" {
		attrs = append(attrs, str(LogFieldError, r.Error))
	}
	if r.MaxTokens > 0 {
		attrs = append(attrs, integer(LogFieldMaxTokens, r.MaxTokens))
	}
	if r.RequestBytes >= 0 {
		attrs = append(attrs, integer(LogFieldRequestBytes, r.RequestBytes))
	}
	if r.ResponseID != "" {
		attrs = append(attrs, str(LogFieldResponseID, r.ResponseID))
	}
	if r.ServiceTier != "" {
		attrs = append(attrs, str(LogFieldServiceTier, r.ServiceTier))
	}
	if r.Duration > 0 {
		attrs = append(attrs, integer(LogFieldDuration, millis(r.Duration)))
	}
	if r.TTFT > 0 {
		attrs = append(attrs, integer(LogFieldTTFT, millis(r.TTFT)))
	}
	// Totals: the input includes the cache reads and writes, the output
	// includes the reasoning. The receiver takes the parts out again.
	if r.InputKnown {
		attrs = append(attrs,
			integer(LogFieldInput, r.InputTokens+r.CacheReadTokens+r.CacheWriteTokens),
			integer(LogFieldCacheRead, r.CacheReadTokens),
			integer(LogFieldCacheWrite, r.CacheWriteTokens))
	}
	if r.OutputKnown {
		out := r.OutputTokens
		if r.ReasoningKnown {
			out += r.ReasoningTokens
		}
		attrs = append(attrs, integer(LogFieldOutput, out))
	}
	if r.ReasoningKnown {
		attrs = append(attrs, integer(LogFieldReasoning, r.ReasoningTokens))
	}
	ns := uint64(at.UnixNano())
	return &logspb.LogRecord{TimeUnixNano: ns, ObservedTimeUnixNano: ns, Attributes: attrs}
}

// millis is d in whole milliseconds, rounded up, so a time above 0 is never sent as 0.
func millis(d time.Duration) int64 {
	return int64((d + time.Millisecond - 1) / time.Millisecond)
}

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func integer(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func boolean(k string, v bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}}}
}
