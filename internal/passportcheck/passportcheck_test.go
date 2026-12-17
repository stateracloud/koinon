// SPDX-License-Identifier: Apache-2.0

package passportcheck_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passport/passporttest"
	"github.com/stateracloud/koinon/internal/passportcheck"
	"github.com/stateracloud/koinon/internal/project"
)

// The passport check of Koinon's own tool servers (ADR 0073 amendment 2026-12-14): a tools/call or tools/list is
// served only with a valid passport for the server's audience, whose agent and org are the caller of the agent header.
var _ = Describe("the passport check of Koinon's own tool servers", func() {
	const (
		issuer   = "http://koinon-api.koinon.svc.cluster.local:8080"
		audience = "http://koinon-api-tools.koinon.svc:8081/mcp"
		orgID    = "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90"
		agentID  = "7e2b9f4a-1c3d-4e5f-8a6b-9c0d1e2f3a4b"
	)
	agent := gateway.AgentRef{Org: "acme", Name: agentID}

	var (
		signer *jws.PassportSigner
		served int
		logs   *bytes.Buffer
		h      http.Handler
		now    time.Time
	)
	BeforeEach(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		signer, err = jws.NewPassportSigner(key)
		Expect(err).NotTo(HaveOccurred())
		now = time.Now()
		v, err := passport.NewVerifier(passport.Config{Issuer: issuer, Audience: issuer, Keys: passporttest.NewKeys(signer.PublicJWK())})
		Expect(err).NotTo(HaveOccurred())
		served, logs = 0, &bytes.Buffer{}
		h = passportcheck.Handler(passportcheck.Config{
			Verifier: v,
			Audience: func(*http.Request) string { return audience },
			OrgID: func(_ context.Context, slug string) (string, error) {
				if slug == "acme" {
					return orgID, nil
				}
				return "", errors.New("no such org")
			},
			Log: slog.New(slog.NewTextHandler(logs, nil)),
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// The next handler still reads the whole body.
			b, _ := io.ReadAll(r.Body)
			Expect(json.Valid(b)).To(BeTrue())
			served++
			w.WriteHeader(http.StatusOK)
		}))
	})

	// claims are the claims of a good passport for a tools/call of create_pull_request.
	claims := func() map[string]any {
		return map[string]any{
			"iss": issuer, "sub": "koinon:" + orgID + ":" + agentID, "aud": audience,
			"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": "jti-test-0123456789abcdef",
			project.Domain: map[string]any{"org": orgID, "agent": agentID, "run": "run-1", "scope": "tools/call", "tool": "create_pull_request"},
		}
	}
	sign := func(c map[string]any) string {
		GinkgoHelper()
		b, err := json.Marshal(c)
		Expect(err).NotTo(HaveOccurred())
		tok, err := signer.Sign(b)
		Expect(err).NotTo(HaveOccurred())
		return tok
	}
	koinon := func(c map[string]any) map[string]any { return c[project.Domain].(map[string]any) }
	send := func(method, tool string, passports ...string) *httptest.ResponseRecorder {
		GinkgoHelper()
		params := `{}`
		if tool != "" {
			params = `{"name":"` + tool + `","arguments":{}}`
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		req.Header.Set(gateway.AgentHeader, agent.String())
		for _, p := range passports {
			req.Header.Add(gateway.PassportHeader, p)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("serves a tools/call with a passport for the audience, the agent and the tool", func() {
		Expect(send("tools/call", "create_pull_request", sign(claims())).Code).To(Equal(http.StatusOK))
		Expect(served).To(Equal(1))
	})

	It("serves a tools/list with a tools/list passport", func() {
		c := claims()
		koinon(c)["scope"] = "tools/list"
		delete(koinon(c), "tool")
		Expect(send("tools/list", "", sign(c)).Code).To(Equal(http.StatusOK))
	})

	It("lets the other messages of the session through with no passport", func() {
		for _, m := range []string{"initialize", "notifications/initialized", "ping", "prompts/list"} {
			Expect(send(m, "").Code).To(Equal(http.StatusOK), m)
		}
		Expect(served).To(Equal(4))
	})

	DescribeTable("refuses, and the server does not run",
		func(mut func(c map[string]any) (method, tool string, passports []string)) {
			c := claims()
			method, tool, passports := mut(c)
			rec := send(method, tool, passports...)
			Expect(rec.Code).To(Equal(http.StatusForbidden))
			Expect(rec.Body.String()).To(ContainSubstring("passport"))
			Expect(served).To(BeZero())
			Expect(logs.String()).NotTo(ContainSubstring("eyJ"), "no log line holds a passport")
		},
		Entry("no passport", func(map[string]any) (string, string, []string) { return "tools/call", "create_pull_request", nil }),
		Entry("two passports", func(c map[string]any) (string, string, []string) {
			return "tools/call", "create_pull_request", []string{sign(c), sign(c)}
		}),
		Entry("another audience", func(c map[string]any) (string, string, []string) {
			c["aud"] = "http://koinon-api-tools.koinon.svc:8081/mcp-koinon"
			return "tools/call", "create_pull_request", []string{sign(c)}
		}),
		Entry("another agent", func(c map[string]any) (string, string, []string) {
			koinon(c)["agent"] = "11111111-2222-4333-8444-555555555555"
			return "tools/call", "create_pull_request", []string{sign(c)}
		}),
		Entry("another org", func(c map[string]any) (string, string, []string) {
			koinon(c)["org"] = "11111111-2222-4333-8444-555555555555"
			return "tools/call", "create_pull_request", []string{sign(c)}
		}),
		Entry("another tool", func(c map[string]any) (string, string, []string) {
			return "tools/call", "merge_pull_request", []string{sign(c)}
		}),
		Entry("a list passport on a call", func(c map[string]any) (string, string, []string) {
			koinon(c)["scope"] = "tools/list"
			delete(koinon(c), "tool")
			return "tools/call", "create_pull_request", []string{sign(c)}
		}),
		Entry("a call passport on a list", func(c map[string]any) (string, string, []string) {
			return "tools/list", "", []string{sign(c)}
		}),
		Entry("an expired passport", func(c map[string]any) (string, string, []string) {
			c["iat"], c["exp"] = now.Add(-20*time.Minute).Unix(), now.Add(-10*time.Minute).Unix()
			return "tools/call", "create_pull_request", []string{sign(c)}
		}),
		Entry("a passport of a key the table does not hold", func(c map[string]any) (string, string, []string) {
			key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			other, _ := jws.NewPassportSigner(key)
			b, _ := json.Marshal(c)
			tok, _ := other.Sign(b)
			return "tools/call", "create_pull_request", []string{tok}
		}),
	)

	DescribeTable("refuses a body it cannot read as the SDK does, and the server does not run",
		func(body string) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set(gateway.AgentHeader, agent.String())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			Expect(rec.Code).To(Equal(http.StatusForbidden))
			Expect(served).To(BeZero())
		},
		Entry("a batch", `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_pull_request"}}]`),
		Entry("a method key twice", `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"ping","params":{}}`),
		Entry("a params key twice", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{},"params":{}}`),
		Entry("two values", `{"jsonrpc":"2.0","id":1,"method":"ping"} {"method":"tools/call"}`),
		Entry("not JSON", `{"jsonrpc":`),
	)

	It("reads the method and the tool with their exact names, as the SDK does", func() {
		// The SDK reads "method" and "name" only. A key with other letter case is not the method.
		c := claims()
		body := `{"jsonrpc":"2.0","id":1,"Method":"ping","method":"tools/call","params":{"Name":"other","name":"create_pull_request"}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set(gateway.AgentHeader, agent.String())
		req.Header.Set(gateway.PassportHeader, sign(c))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK))

		req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"Method":"tools/call","method":"tools/call","params":{"name":"merge_pull_request"}}`))
		req.Header.Set(gateway.AgentHeader, agent.String())
		req.Header.Set(gateway.PassportHeader, sign(c))
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusForbidden), "the passport is for another tool")
	})

	It("refuses every call and list without a verifier, and never falls back to the agent header (D6)", func() {
		h = passportcheck.Handler(passportcheck.Config{
			Audience: func(*http.Request) string { return audience },
			OrgID:    func(context.Context, string) (string, error) { return orgID, nil },
		}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served++ }))
		Expect(send("tools/call", "create_pull_request", sign(claims())).Code).To(Equal(http.StatusForbidden))
		Expect(send("tools/list", "").Code).To(Equal(http.StatusForbidden))
		Expect(send("initialize", "").Code).To(Equal(http.StatusOK))
		Expect(served).To(Equal(1))
	})
})
