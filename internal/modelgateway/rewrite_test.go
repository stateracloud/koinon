// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

// The body rewrite changes only the members that a rule names (#1836): every other member reaches the provider as the
// client wrote it, and the gateway does not decode and encode the whole body again.
var _ = Describe("the rewrite of a request body (#1836)", func() {
	It("changes only the members that a rule names, keeps one member for each key and writes an escaped key as it was read", func(ctx SpecContext) {
		got := make(chan string, 1)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got <- string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`)
		}))
		DeferCleanup(up.Close)
		gw := modelgateway.New(modelgateway.Options{})
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1",
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())

		// The rules of chat completions set stream_options on a stream and remove service_tier in any casing and
		// spelling; a custom provider gets no service_tier back.
		// %u stands for a JSON escape (a backslash and u): the key m%u0061x_tokens is max_tokens, and
		// %u0073ervice_tier is service_tier.
		esc := func(s string) string { return strings.ReplaceAll(s, "%u", string(rune(92))+"u") }
		body := esc(`{ "model" : "m",  "messages": [ {"role":"user", "content":"<b>hi</b> %u00e9"} ],` +
			`"temperature":0.5, "m%u0061x_tokens": 5, "stream_options":{"x":1}, "temperature":0.7,` +
			`"stream":true, "%u0073ervice_tier":"priority" }`)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+k.Material)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))

		var upstream string
		Eventually(got).WithContext(ctx).Should(Receive(&upstream))
		Expect(upstream).To(Equal(esc(`{"model":"m","messages":[ {"role":"user", "content":"<b>hi</b> %u00e9"} ],` +
			`"max_tokens":5,"stream_options":{"include_usage":true},"temperature":0.7,"stream":true}`)))
	})
})
