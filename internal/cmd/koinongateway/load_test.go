// SPDX-License-Identifier: Apache-2.0

//go:build load

package koinongateway

// The load suite of koinon-gateway, MCP path (issue 280; the model path is in model_load_test.go). It
// runs only with the build tag "load" and the Ginkgo label "load": `make load-gateway`
// (docs/dev/load-tests.md). The gateway runs in this process (run, as main calls it), follows a State
// stream of this process and calls the fake MCP server cmd/koinon-fakemcp, which runs as a process of
// its own.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/loadtest"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

var _ = Describe("koinon-gateway under load", Label("load"), Ordered, func() {
	const driver = "koinon-gateway"
	var (
		fake    *loadtest.FakeMCP
		store   *memStore
		api     *httptest.Server
		tokenFn string
		results []loadtest.Result
	)
	agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}

	endpoint := func(addr string) loadtest.Endpoint {
		return loadtest.Endpoint{
			Driver: driver, URL: "http://" + addr + mcpPath, Headers: map[string]string{"Authorization": "Bearer " + fakeKey},
			Tool: "tools_read_item", StreamTool: "tools_stream_progress",
		}
	}
	// replica starts one koinon-gateway process of this run. Cancelling its context is SIGTERM.
	replica := func(shutdownDelay time.Duration) (addr string, term func(), done <-chan error) {
		cfg := loadConfig(api.URL, tokenFn)
		cfg.mcpPath, cfg.drain, cfg.shutdownDelay = true, 20*time.Second, shutdownDelay
		term, done = startReplica(cfg)
		return cfg.listenAddr, term, done
	}

	BeforeAll(func(ctx SpecContext) {
		var err error
		fake, err = loadtest.StartFakeMCP(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(fake.Stop)

		// The gateway reads no plaintext credential (ADR 0097 12.5 step 3): the fake server's credential is
		// sealed to a gateway key, which the replicas open it with.
		var keyFile string
		keyFile, loadCredentialKeys = sealCredential(GinkgoT().TempDir(), loadtest.FakeMCPToken)
		DeferCleanup(func() { loadCredentialKeys = nil })
		u := staterev.Snapshot(gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{{
					Name: "tools", URL: fmt.Sprintf("http://127.0.0.1:%d/mcp", fake.Port),
					CredentialHeader: "X-Api-Key", CredentialFile: keyFile,
				}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tools", All: true}}},
			},
		})
		u.Revision = 1
		store = &memStore{cur: u}
		api = stateAPI(store, http.NotFoundHandler())
		tokenFn = writeToken()
	}, NodeTimeout(3*time.Minute))

	AfterAll(func() { Expect(loadtest.Save(results)).To(Succeed()) })

	It("serves sustained concurrent tool calls", func(ctx SpecContext) {
		addr, _, _ := replica(time.Second)
		ep := endpoint(addr)
		for _, conc := range loadtest.Levels() {
			res, err := ep.ToolCalls(ctx, conc, 2*time.Second, loadtest.Duration())
			Expect(err).NotTo(HaveOccurred())
			results = append(results, res)
			Expect(res.Calls).To(BeNumerically(">", 0), "calls are served at %d sessions", conc)
			// A full run fails here at 256 sessions: the gateway drops calls ("the MCP server did not answer";
			// 4.8 % in a run of 2026-12-10, 12.8 % and 17.2 % in the baselines of docs/dev/load-tests.md). The
			// check stays strict. #1858 tracks the fix.
			Expect(res.Errors).To(BeZero(), "the MCP path drops no call at %d sessions: %v", conc, res.ErrorKinds)
		}
	}, SpecTimeout(30*time.Minute))

	It("holds long streams open", func(ctx SpecContext) {
		addr, _, _ := replica(time.Second)
		res, err := endpoint(addr).Streams(ctx, 64, 20, 500*time.Millisecond, loadtest.Duration()+10*time.Second)
		Expect(err).NotTo(HaveOccurred())
		results = append(results, res)
		// A call with a progress token gets an event stream with every progress notification (#1744).
		Expect(res.Errors).To(BeZero(), "no stream fails: %v", res.ErrorKinds)
		Expect(res.Notes["progressExpected"]).To(BeNumerically(">", 0))
		Expect(res.Notes["progressReceived"]).To(BeNumerically(">=", res.Notes["progressExpected"]), "the gateway forwards every notification")
	}, SpecTimeout(10*time.Minute))

	It("drains: serves for the shutdown delay after SIGTERM and lets calls in flight finish", func(ctx SpecContext) {
		const shutdownDelay = 2 * time.Second
		const termAt = 4 * time.Second
		addr, term, done := replica(shutdownDelay)
		ep := endpoint(addr)
		// Calls of one second each (stream tool), so some are in flight at the signal.
		res, err := ep.Custom(ctx, loadtest.Spec{
			Name: "drain after SIGTERM (stream 4x250ms)", Concurrency: 32, Duration: 9 * time.Second,
			NewWorker: func(ctx context.Context, _ int) (loadtest.Worker, error) {
				return ep.NewStreamWorker(ctx, 4, 250*time.Millisecond)
			},
			DuringAfter: termAt,
			During:      func(context.Context) error { term(); return nil },
		})
		Expect(err).NotTo(HaveOccurred())
		results = append(results, res)
		Eventually(done, racescale.D(30*time.Second)).Should(Receive(BeNil()), "run returns without an error")
		// The first failed call starts after the shutdown delay, not at the signal.
		Expect(res.Errors).To(BeNumerically(">", 0), "the replica is gone at the end of the run")
		Expect(res.FirstError).To(BeNumerically(">=", termAt+shutdownDelay-500*time.Millisecond))
	}, SpecTimeout(10*time.Minute))
})

// Fixed IDs of the fake MCP server's credential: the binding of its envelope and its file name.
const (
	loadCredOrg    = "11111111-1111-4111-8111-111111111111"
	loadCredServer = "22222222-2222-4222-8222-222222222222"
)

// sealCredential seals value to a new gateway key as koinon-api seals an MCP credential (envelope v2,
// ADR 0097 decision 12), and writes it in dir under the name the reconciler gives it
// (mcpcredfile.SealedName). It returns the file and the keyring that opens it.
func sealCredential(dir, value string) (string, *secretstore.RecipientKeyring) {
	GinkgoHelper()
	key, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
	Expect(err).NotTo(HaveOccurred())
	var org, server pgtype.UUID
	Expect(org.Scan(loadCredOrg)).To(Succeed())
	Expect(server.Scan(loadCredServer)).To(Succeed())
	env, err := secretstore.SealV2(key.Public(), mcpcredfile.Binding(org.String(), server.String()), []byte(value))
	Expect(err).NotTo(HaveOccurred())
	raw, err := json.Marshal(env)
	Expect(err).NotTo(HaveOccurred())
	p := filepath.Join(dir, mcpcredfile.SealedName(org, server, raw))
	Expect(os.WriteFile(p, raw, 0o600)).To(Succeed())
	return p, secretstore.NewRecipientKeyring(key)
}
