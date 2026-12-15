// SPDX-License-Identifier: Apache-2.0

//go:build load

package koinongateway

// The usage export under load (#1877): two model-path replicas export their usage records to the real
// OTLP receiver of koinon-api, which writes them to the ledger on Postgres. Same rules as load_test.go:
// the build tag "load", the Ginkgo label "load", `make load-gateway`.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/loadtest"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	"github.com/stateracloud/koinon/internal/ledger"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/pricing"
)

// The load of the export spec: 200 model calls per second over two replicas, for one minute, for an
// agent with 50,000 entries in its budget window. The ledger grows by 12,000 entries over the run.
const (
	ledgerLoadRate     = 200
	ledgerLoadDuration = time.Minute
	ledgerLoadHistory  = 50000
)

// droppedRecords reads koinon_gateway_usage_records_dropped_total from a replica's metrics listener.
func droppedRecords(ctx context.Context, addr string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	Expect(err).NotTo(HaveOccurred())
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "koinon_gateway_usage_records_dropped_total "); ok {
			return v
		}
	}
	Fail("the replica has no koinon_gateway_usage_records_dropped_total")
	return ""
}

var _ = Describe("koinon-gateway under load, the usage export to the ledger", Label("load"), func() {
	It("writes one ledger entry per served call, and drops no record, also at shutdown", func(ctx SpecContext) {
		db := pgtest.Start(ctx, pgtest.Durable())
		q := store.New(db)

		// One org with one active agent. Its spend limit is far above the run's spend: the spec
		// measures the export, not the stop.
		var org, user pgtype.UUID
		Expect(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx,
				`INSERT INTO orgs (slug, display_name, kind) VALUES ('acme', 'Load', 'personal') RETURNING id`).Scan(&org); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx,
				`INSERT INTO users (oidc_issuer, oidc_subject, personal_org_id) VALUES ('https://idp.test', 'load', $1) RETURNING id`,
				org).Scan(&user); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'owner')`, org, user)
			return err
		})).To(Succeed())
		var agentID pgtype.UUID
		Expect(db.QueryRow(ctx, `INSERT INTO agents (org_id, id, display_name, harness, created_by)
			VALUES ($1, uuidv7(), 'load', 'opencode', $2) RETURNING id`, org, user).Scan(&agentID)).To(Succeed())
		version, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{
			OrgID: org, AgentID: agentID, CreatedBy: user, Config: []byte(`{"instructions":"","limits":{"spendUSD":"1000000"}}`),
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: agentID, VersionID: version.ID, ActivatedBy: user})
		Expect(err).NotTo(HaveOccurred())

		// A busy org: the agent has spent all morning. Its window holds ledgerLoadHistory earlier entries,
		// which every budget check of the run sums.
		_, err = db.Exec(ctx, `INSERT INTO spend_entries (org_id, agent_id, principal, request_id, key_id, model,
				input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, reasoning_known,
				cost_usd, priced, estimated, cost_flagged, occurred_at, provisional, reserve_usd)
			SELECT $1, $2, 'agent', 'load-history-' || g, 'k1', $3, 10, 10, 0, 0, 0, false,
				0.00002, true, false, false, now() - interval '30 minutes' + g * interval '1 millisecond', false, 0
			FROM generate_series(1, $4::int) AS g`, org, agentID, loadtest.ModelChat, ledgerLoadHistory)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(ctx, `VACUUM ANALYZE spend_entries`)
		Expect(err).NotTo(HaveOccurred())

		fake, err := loadtest.StartFakeModel(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(fake.Stop)
		price := &gateway.Price{Input: loadInputPrice, Output: loadOutputPrice}
		st := gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: gateway.AgentRef{Org: "acme", Name: agentID.String()}, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: "acme", Name: "fake", Type: "custom", BaseURL: fake.BaseURL(),
				Models: []gateway.Model{{Name: loadtest.ModelChat, Format: modelformat.OpenAI, Price: price}},
			}}},
		}
		u := staterev.Snapshot(st)
		u.Revision = 1
		// koinon-api: the State stream, and the OTLP receiver that writes to the ledger.
		// The load model is at a custom provider, which the price list does not price: the ledger charges
		// the fallback price and warns once per entry. Only errors go to the log.
		log := slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelError}))
		ing := &ledger.Ingester{DB: db, Log: log, Prices: prices.NewResolver(pricing.Embedded())}
		apiURL := stateAPI(&memStore{cur: u}, usagewire.Handler(ing, log)).URL
		tokenFile := writeToken()

		type replica struct {
			base, metrics string
			term          func()
			done          <-chan error
		}
		var reps []replica
		for range 2 {
			cfg := loadConfig(apiURL, tokenFile)
			cfg.modelPath, cfg.mcpPath, cfg.modelCopies, cfg.drain, cfg.shutdownDelay = true, false, 1, 20*time.Second, 50*time.Millisecond
			cfg.metricsAddr = anyPort
			holdListeners(&cfg)
			term, done := startReplica(cfg)
			reps = append(reps, replica{base: "http://" + cfg.listenAddr + "/v1", metrics: cfg.metricsAddr, term: term, done: done})
		}

		// A pacer hands out ledgerLoadRate calls per second; a worker without a call waits.
		pctx, stopPace := context.WithCancel(ctx)
		defer stopPace()
		calls := make(chan struct{})
		go func() {
			tick := time.NewTicker(time.Second / ledgerLoadRate)
			defer tick.Stop()
			for {
				select {
				case <-pctx.Done():
					return
				case <-tick.C:
					select {
					case calls <- struct{}{}:
					default:
					}
				}
			}
		}()
		ep := loadtest.ModelEndpoint{Driver: "koinon-gateway", BaseURL: reps[0].base, Key: fakeKey}
		var served [2]int64
		var mu sync.Mutex
		res, err := ep.Custom(ctx, loadtest.Spec{
			Name: fmt.Sprintf("usage export to the ledger (%d calls/s, 2 replicas)", ledgerLoadRate), Concurrency: 64, Duration: ledgerLoadDuration,
			NewWorker: func(_ context.Context, w int) (loadtest.Worker, error) {
				r := w % len(reps)
				e := loadtest.ModelEndpoint{BaseURL: reps[r].base, Key: fakeKey}
				return loadtest.Worker{Op: func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-calls:
					}
					_, err := e.Do(ctx, loadtest.ModelCall{Model: loadtest.ModelChat})
					if err == nil {
						mu.Lock()
						served[r]++
						mu.Unlock()
					}
					return err
				}}, nil
			},
		})
		stopPace()
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Errors).To(BeZero(), "every call is served: %v", res.ErrorKinds)
		Expect(res.Throughput).To(BeNumerically(">=", 0.9*ledgerLoadRate), "the run holds the rate")

		for i, r := range reps {
			Expect(droppedRecords(ctx, r.metrics)).To(Equal("0"), "replica %d drops no record from its queue", i)
			r.term()
		}
		for i, r := range reps {
			Eventually(r.done, racescale.D(60*time.Second)).Should(Receive(BeNil()), "replica %d stops", i)
		}
		// The replicas have stopped: what the ledger has now is all it gets. A record still queued at
		// shutdown, past the flush limit, is lost.
		var entries int64
		Expect(db.QueryRow(ctx, `SELECT count(*) FROM spend_entries WHERE org_id = $1 AND request_id NOT LIKE 'load-history-%'`, org).Scan(&entries)).To(Succeed())
		Expect(entries).To(Equal(served[0]+served[1]), "one ledger entry per served call")
		res.Notes = map[string]float64{"servedCalls": float64(served[0] + served[1]), "ledgerEntries": float64(entries)}
		Expect(loadtest.Save([]loadtest.Result{res})).To(Succeed())
	}, SpecTimeout(15*time.Minute))
})
