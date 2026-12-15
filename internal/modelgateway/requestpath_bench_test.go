// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

// answerTransport answers every upstream request in process with a short JSON answer, after it reads the
// request body, so a benchmark measures the request path of the gateway and not a network.
type answerTransport struct{}

func (answerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()
	body := `{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r,
	}, nil
}

// benchBody is a request body of about size bytes in the format: a conversation of text messages of 4 KiB each,
// and one tool, as a long-context agent turn sends.
func benchBody(format modelformat.Format, size int) []byte {
	text := strings.Repeat("a long context line of the agent's conversation. ", 4096/50)
	var msgs []any
	for n := 0; n < size; n += len(text) + 40 {
		role := "user"
		if len(msgs)%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": text})
	}
	body := map[string]any{"model": "m", "stream": false, "max_tokens": 1024, "messages": msgs}
	if format == modelformat.Anthropic {
		body["tools"] = []any{map[string]any{"name": "read", "input_schema": map[string]any{"type": "object"}}}
	} else {
		body["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "read"}}}
	}
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return b
}

// BenchmarkRequestPath measures the memory that the gateway allocates for one model call, from the request body
// to the upstream request, at 1 MiB and 8 MiB (#1836). The upstream answers in process.
func BenchmarkRequestPath(b *testing.B) {
	for _, format := range []modelformat.Format{modelformat.OpenAI, modelformat.Anthropic} {
		for _, mib := range []int{1, 8} {
			b.Run(string(format)+"/"+strconv.Itoa(mib)+"MiB", func(b *testing.B) {
				gw := modelgateway.New(modelgateway.Options{HTTPClient: &http.Client{Transport: answerTransport{}}})
				k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
				if err != nil {
					b.Fatal(err)
				}
				_, err = gw.ApplyModel(context.Background(), gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
					Org: "acme", Name: "p", Type: "custom", BaseURL: "http://upstream.example/v1",
					Models: []gateway.Model{{Name: "m", Format: format, Price: &gateway.Price{Input: "1", Output: "1"}}},
				}}})
				if err != nil {
					b.Fatal(err)
				}
				body := benchBody(format, mib<<20)
				r, err := gateway.RenderingOf(gateway.Model{Format: format})
				if err != nil {
					b.Fatal(err)
				}
				path := r.Path
				h := gw.Handler()
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, path, bytes.NewReader(body))
					req.Header.Set("Authorization", "Bearer "+k.Material)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
					}
				}
			})
		}
	}
}
