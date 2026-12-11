// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/modelformat"
)

// FuzzJSONScan checks the scan of a JSON value read in two parts against encoding/json, for any input
// below the usage limit: it never panics; a body is complete exactly when json.Valid accepts it, and its
// usage is the first top-level "usage" object (bodyUsage); and a Responses data line scanned as a line
// longer than maxLine is read as the short line is read (sseTap.data, json.Unmarshal).
func FuzzJSONScan(f *testing.F) {
	for _, s := range []string{
		`]]{"usage":{}}`,
		`]]{`,
		`{"usage":{"prompt_tokens":2,"completion_tokens":1},"usage":{"prompt_tokens":3}}`,
		`{"usage":null,"usage":{"input_tokens":4,"output_tokens":2}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":1},"usage":{"input_tokens":3}}}`,
		`{"type":"response.in_progress","response":{"usage":{"input_tokens":1}},"type":"response.completed"}`,
		`{"Type":"response.failed","RESPONSE":{"Usage":{"output_tokens":1,"output_tokens_details":{"reasoning_tokens":1}}}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":1}}`,
		`{"type":"error","code":"server_error","message":"x"}`,
		`{"type":"response.incomplete","error":null,"response":null,"response":{"usage":{"input_tokens":5}}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":-0.5e+3}}}`,
		`[1,true,null,"a\"b",{"a":[]}]`,
		`{"a":tru}`,
		`-01`,
		` {"usage":{"input_tokens":1}} `,
		`{"service_tier":"priority","usage":{"prompt_tokens":2}}`,
		`{"usage":{"prompt_tokens":2},"service_tier":"a","service_tier":7}`,
		`{"usage":{"prompt_tokens":2},"Service_Tier":"priority"}`,
		`{"service_tier":"` + strings.Repeat(`\u0041`, 70) + `","usage":{}}`,
		`{"service_tier":"` + strings.Repeat("t", 400) + `"}`,
		`{"type":"response.completed","response":{"service_tier":"priority","SERVICE_TIER":null,"usage":{"input_tokens":1}}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":1},"service_tier":{"a":1}}}`,
		`{"type":"response.completed","service_tier":"x","response":{"service_tier":"` + strings.Repeat(`\u00e9`, 66) + `"}}`,
	} {
		f.Add([]byte(s), uint16(len(s)/2))
	}
	f.Fuzz(func(t *testing.T, data []byte, cut uint16) {
		if len(data) >= maxUsageObject {
			return
		}
		c := int(cut) % (len(data) + 1)
		valid := json.Valid(data)
		for _, format := range []modelformat.Format{modelformat.OpenAI, modelformat.Anthropic, modelformat.Responses} {
			jt := newJSONTap(format)
			jt.feed(data[:c])
			jt.feed(data[c:])
			got, complete := jt.result()
			if complete != valid {
				t.Fatalf("%s body %q: complete %v, json.Valid %v", format, data, complete, valid)
			}
			if want := bodyUsage(format, data); got != want {
				t.Fatalf("%s body %q: usage %+v, want %+v", format, data, got, want)
			}
		}

		short := newSSETap(modelformat.Responses)
		short.data(data)
		long := newSSETap(modelformat.Responses)
		long.big = newJSONScan(scanEvent)
		long.hold(data[:c])
		long.hold(data[c:])
		long.endLine()
		if long.c != short.c || long.done != short.done || long.errEvent != short.errEvent {
			t.Fatalf("event %q: scanned %+v done %v error %v, parsed %+v done %v error %v",
				data, long.c, long.done, long.errEvent, short.c, short.done, short.errEvent)
		}
	})
}

// bodyUsage is the usage of a body as encoding/json reads it, by the semantics the tap kept from before
// it scanned: the first top-level member named exactly "usage" whose value is an object, and none when
// that object is not a usage or the body is not one JSON value. On the OpenAI formats its tier is the
// last top-level member named exactly "service_tier", read as a tierName.
func bodyUsage(format modelformat.Format, data []byte) counts {
	var c counts
	if !json.Valid(data) {
		return c
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return c
	}
	gotUsage := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return counts{}
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return counts{}
		}
		if key == "service_tier" && format != modelformat.Anthropic {
			var t tierName
			_ = json.Unmarshal(raw, &t)
			c.tier = string(t)
			continue
		}
		if gotUsage || key != "usage" || !bytes.HasPrefix(bytes.TrimLeft(raw, " \t\r\n"), []byte("{")) {
			continue
		}
		gotUsage = true
		var w wireUsage
		if json.Unmarshal(raw, &w) == nil {
			c.merge(format, &w)
		}
	}
	return c
}
