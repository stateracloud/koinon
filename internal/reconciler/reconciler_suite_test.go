// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/secretstore/secretstoretest"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/pricing"
)

var (
	pool *pgxpool.Pool
	q    *store.Queries
	// ring seals the providers' and connections' secrets of every spec; one keyring for the
	// suite, because a pass reads the providers of every org in the shared database.
	ring = secretstoretest.Keyring()
)

func TestReconciler(t *testing.T) {
	RegisterFailHandler(Fail)
	// A pass reads Postgres and the fakes under -race and -p: the 1 s default is too short (issues 994, 660).
	// Eventually returns at the first success; the window only tells a hang from a slow machine.
	SetDefaultEventuallyTimeout(racescale.D(10 * time.Second))
	RunSpecs(t, "Reconciler Suite")
}

var _ = BeforeSuite(func(ctx SpecContext) {
	pool = pgtest.Start(ctx)
	q = store.New(pool)
	_, err := pool.Exec(ctx, fakeGatewayAckTrigger)
	Expect(err).NotTo(HaveOccurred())
}, NodeTimeout(3*time.Minute))

// Every spec starts from an empty database, because a pass walks every org.
var _ = BeforeEach(func(ctx SpecContext) {
	pgtest.TruncateOrgs(ctx, pool)
})

var seq atomic.Int64

func uniq(prefix string) string { return fmt.Sprintf("%s-%d", prefix, seq.Add(1)) }

// newOrg creates an org with a manual owner.
func newOrg(ctx context.Context) (org, user pgtype.UUID) {
	return newOrgWithID(ctx, "")
}

// newOrgWithID is newOrg with a fixed org UUID; empty lets the database choose one.
func newOrgWithID(ctx context.Context, id string) (org, user pgtype.UUID) {
	return newOrgWith(ctx, id, uniq("org"))
}

// newOrgWithSlug is newOrg with a fixed slug.
func newOrgWithSlug(ctx context.Context, slug string) (org, user pgtype.UUID) {
	return newOrgWith(ctx, "", slug)
}

func newOrgWith(ctx context.Context, id, slug string) (org, user pgtype.UUID) {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx,
			`INSERT INTO orgs (id, slug, display_name, kind)
			 VALUES (coalesce(nullif($2, '')::uuid, uuidv7()), $1, 'Personal', 'personal') RETURNING id`,
			slug, id).Scan(&org); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO users (oidc_issuer, oidc_subject, personal_org_id) VALUES ('https://idp.test', $1, $2) RETURNING id`,
			uniq("sub"), org).Scan(&user); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'owner')`,
			org, user)
		return err
	})
	Expect(err).NotTo(HaveOccurred())
	return org, user
}

// newAgent creates and activates an OpenCode agent.
func newAgent(ctx context.Context, org, user pgtype.UUID) store.Agent {
	return newAgentWithConfig(ctx, org, user, `{"instructions":"help"}`)
}

// newAgentWithConfig creates and activates an OpenCode agent whose version has config. The agent is
// keep-warm (the reconciler's default cap is two per org), so its sandbox exists after the first
// pass as most specs expect; a spec about the on-demand start or the idle stop uses newOnDemandAgent.
func newAgentWithConfig(ctx context.Context, org, user pgtype.UUID, config string) store.Agent {
	agent := newOnDemandAgent(ctx, org, user, config)
	keepWarm(ctx, org, agent.ID)
	return agent
}

// keepWarm marks an activated agent keep-warm, so its sandbox exists after the first pass.
func keepWarm(ctx context.Context, org, agent pgtype.UUID) {
	GinkgoHelper()
	_, err := q.SetAgentKeepWarm(ctx, store.SetAgentKeepWarmParams{OrgID: org, ID: agent, KeepWarm: true})
	Expect(err).NotTo(HaveOccurred())
}

// coolDown ends an agent's keep-warm request once its sandbox exists, for the specs about the idle
// stop: from then on the sandbox is stopped when idle and starts again on demand.
func coolDown(ctx context.Context, org pgtype.UUID, agents ...pgtype.UUID) {
	GinkgoHelper()
	for _, a := range agents {
		_, err := q.SetAgentKeepWarm(ctx, store.SetAgentKeepWarmParams{OrgID: org, ID: a, KeepWarm: false})
		Expect(err).NotTo(HaveOccurred())
	}
}

// newOnDemandAgent creates and activates an OpenCode agent that is not keep-warm: its sandbox
// starts with the first run, not with the activation (old issue 315).
func newOnDemandAgent(ctx context.Context, org, user pgtype.UUID, config string) store.Agent {
	agent, err := q.CreateAgent(ctx, store.CreateAgentParams{
		OrgID: org, DisplayName: "Repo helper with a long display name that is no sandbox name",
		Harness: harness.OpenCode, CreatedBy: user,
	})
	Expect(err).NotTo(HaveOccurred())
	version, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{
		OrgID: org, AgentID: agent.ID, Config: []byte(config), CreatedBy: user,
	})
	Expect(err).NotTo(HaveOccurred())
	agent, err = q.ActivateAgent(ctx, store.ActivateAgentParams{
		OrgID: org, ID: agent.ID, VersionID: version.ID, ActivatedBy: user,
	})
	Expect(err).NotTo(HaveOccurred())
	return agent
}

// queueRun creates a task for agent and queues a run on it.
func queueRun(ctx context.Context, org, user, agent pgtype.UUID) store.Run {
	t, err := q.CreateTask(ctx, store.CreateTaskParams{OrgID: org, Title: uniq("task"), AgentID: agent, CreatedByKind: store.TaskCreatorKindUser, CreatedByUserID: user})
	Expect(err).NotTo(HaveOccurred())
	run, err := q.CreateRun(ctx, store.CreateRunParams{
		OrgID: org, AgentID: agent, TaskID: t.ID, MaxWallClockSeconds: 1800,
	})
	Expect(err).NotTo(HaveOccurred())
	return run
}

// claimRun takes the org's next run as agentd would and marks it running.
func claimRun(ctx context.Context, org pgtype.UUID) store.Run {
	run, err := q.ClaimNextRun(ctx, store.ClaimNextRunParams{OrgID: org, OwnerID: "agentd-test", LeaseSeconds: 60})
	Expect(err).NotTo(HaveOccurred())
	run, err = q.MarkRunRunning(ctx, store.MarkRunRunningParams{OrgID: org, ID: run.ID, Epoch: run.Epoch})
	Expect(err).NotTo(HaveOccurred())
	return run
}

// dirtyHome plays a harness that ran in the agent's sandbox and ended: a run goes starting ->
// running -> succeeded, which stamps agent_sandboxes.home_dirtied_at (old issue 329).
func dirtyHome(ctx context.Context, org, user, agent pgtype.UUID) store.Run {
	GinkgoHelper()
	queueRun(ctx, org, user, agent)
	run := claimRun(ctx, org)
	run, err := q.FinishRun(ctx, store.FinishRunParams{Outcome: store.RunStateSucceeded, OrgID: org, ID: run.ID, Epoch: run.Epoch})
	Expect(err).NotTo(HaveOccurred())
	return run
}

// fakeModelGateway issues real keys. The state the reconciler published is the latest staterev revision
// (last); a test plays koinon-gateway's copy with ackCopy.
type fakeModelGateway struct {
	mu     sync.Mutex
	issued []gateway.IssuedKey
	// hold, when set, makes IssueKey wait for it to be closed (a slow key store); entered is closed when an
	// IssueKey has started waiting.
	hold    chan struct{}
	entered chan struct{}
	// cancelAt is when an IssueKey saw its context cancelled; issueAt are the starts of every IssueKey.
	cancelAt time.Time
	issueAt  []time.Time
	// cancelLag is how long a cancelled IssueKey takes to return after it saw the cancel (a slow call that
	// unwinds, or a loaded runner). The loop logs why it stopped only after the pass returns.
	cancelLag time.Duration
	// failNext makes the next failNext IssueKey calls fail (a key store that is down for a moment).
	failNext int
}

// failIssues makes the next n IssueKey calls fail.
func (f *fakeModelGateway) failIssues(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext = n
}

func (f *fakeModelGateway) canceledAt() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelAt
}

func (f *fakeModelGateway) applyTimes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.issueAt...)
}

func (f *fakeModelGateway) appliedCount() int { return f.issuedCount() }

func (f *fakeModelGateway) IssueKey(ctx context.Context, agent gateway.AgentRef) (gateway.IssuedKey, error) {
	f.mu.Lock()
	hold, entered := f.hold, f.entered
	f.issueAt = append(f.issueAt, time.Now())
	if f.failNext > 0 {
		f.failNext--
		f.mu.Unlock()
		return gateway.IssuedKey{}, errors.New("fake key store: unavailable")
	}
	f.mu.Unlock()
	if hold != nil {
		if entered != nil {
			close(entered)
		}
		select {
		case <-hold:
		case <-ctx.Done():
			f.mu.Lock()
			f.cancelAt = time.Now()
			lag := f.cancelLag
			f.mu.Unlock()
			time.Sleep(lag)
			return gateway.IssuedKey{}, ctx.Err()
		}
	}
	k, err := gateway.NewKey(agent)
	if err != nil {
		return k, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issued = append(f.issued, k)
	return k, nil
}

func (f *fakeModelGateway) issuedKeys() []gateway.IssuedKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gateway.IssuedKey(nil), f.issued...)
}

func (f *fakeModelGateway) issuedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.issued)
}

// last is the state of the latest published revision.
func (f *fakeModelGateway) last() gateway.State {
	GinkgoHelper()
	u, err := staterev.Latest(context.Background(), pool)
	Expect(err).NotTo(HaveOccurred())
	Expect(u).NotTo(BeNil(), "the reconciler published no revision")
	return staterev.FromProto(u)
}

// ackCopy plays a koinon-gateway copy that is live and has applied the latest revision (both halves).
func ackCopy(ctx context.Context, id string) int64 {
	GinkgoHelper()
	u, err := staterev.Latest(ctx, pool)
	Expect(err).NotTo(HaveOccurred())
	Expect(u).NotTo(BeNil())
	Expect(staterev.TouchCopy(ctx, pool, id, id, true)).To(Succeed())
	for _, h := range []gwv1.Half{gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP} {
		Expect(staterev.Ack(ctx, pool, id, u.Revision, h)).To(Succeed())
	}
	return u.Revision
}

// syncBuffer is a log sink safe for the Run goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// addProvider gives the org an OpenAI-compatible provider with one priced model, as the
// admin API would.
func addProvider(ctx context.Context, org, user pgtype.UUID, name, key, model string) catalog.Provider {
	GinkgoHelper()
	svc := catalog.New(pool, ring, nil)
	actor := audit.User(user)
	p, err := svc.CreateProvider(ctx, org, actor, user, catalog.ProviderInput{
		Name: name, Type: "openai", URL: "http://fakemodel.example.com:8080/v1", APIKey: key,
	})
	Expect(err).NotTo(HaveOccurred())
	_, err = svc.CreateModel(ctx, org, actor, user, catalog.ModelInput{
		ProviderID: p.ID, Name: model,
	})
	Expect(err).NotTo(HaveOccurred())
	_, err = prices.New(pool, nil, pricing.Embedded()).SetOverride(ctx, org, actor, prices.OverrideInput{
		Entry: pricing.Entry{
			ID: "price-" + strings.NewReplacer("/", "-", "_", "-").Replace(strings.ToLower(model)), Provider: "openai", Match: pricing.Match{Glob: model},
			Spec:      pricing.Spec{Prices: pricing.Wire{Input: "1", Output: "2"}},
			Tokenizer: pricing.TokenizerBytes, Ratio: "3.0", MaxOutput: 4096,
		},
		ValidFrom: time.Now().Add(-time.Hour),
	})
	Expect(err).NotTo(HaveOccurred())
	return p
}

// publicDNS resolves every name to a public address, so specs do not depend on real DNS.
var testPolicy = catalog.URLPolicy{
	Resolver: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	},
}

// deleteErr is the error of a DeleteSandbox call, for the specs that check only that.
func deleteErr(_ execution.DeleteOutcome, err error) error { return err }

// ownGatewayCopies labels a spec that registers and acks its own koinon-gateway copies (or needs none live):
// the default copy below is not started for it.
const ownGatewayCopies = "own-gateway-copies"

// Every spec starts with one live, acking gateway copy, so the reconciler serves keys, MCP servers and forge
// credentials as it does in an install (ADR 0132: with no live copy nothing is served). The copy belongs to
// the spec and is gone when it ends.
var _ = BeforeEach(func() {
	if !slices.Contains(CurrentSpecReport().Labels(), ownGatewayCopies) {
		liveGatewayCopy()
	}
})

// fakeGatewayPrefix starts the copy id of every copy liveGatewayCopy registers.
const fakeGatewayPrefix = "fake-gw-"

// fakeGatewayAckTrigger plays the apply step of a koinon-gateway copy that is fast: a stored revision is
// acked, both halves, by every copy whose id starts with fakeGatewayPrefix, in the transaction that stores
// it. So a pass sees the ack of the revision it just stored, as the pass of a real install sees it after the
// copy's wake-up, and a spec needs no second pass. A copy of any other id (a spec that acks by hand) is not
// touched.
const fakeGatewayAckTrigger = `
CREATE OR REPLACE FUNCTION fake_gateway_ack() RETURNS trigger AS $$
BEGIN
  INSERT INTO gateway_state_acks (copy_id, revision, half)
  SELECT c.copy_id, NEW.revision, h.half
  FROM gateway_state_copies c CROSS JOIN (VALUES ('model'), ('mcp')) AS h(half)
  WHERE c.copy_id LIKE 'fake-gw-%'
  ON CONFLICT DO NOTHING;
  RETURN NULL;
END $$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS fake_gateway_ack ON gateway_state_revisions;
CREATE TRIGGER fake_gateway_ack AFTER INSERT ON gateway_state_revisions
  FOR EACH ROW EXECUTE FUNCTION fake_gateway_ack();`

// liveGatewayCopy registers a koinon-gateway copy that is live and acks every State revision (see
// fakeGatewayAckTrigger), until the spec ends. A spec that needs a key, an MCP server or a forge credential
// to be served has one (ADR 0132: with no live copy nothing is served). The copy id is unique to the spec,
// so specs share no copy row. It returns the copy id.
func liveGatewayCopy() string {
	GinkgoHelper()
	id := uniq(fakeGatewayPrefix+"copy") + "/boot1"
	Expect(staterev.TouchCopy(context.Background(), pool, id, id, true)).To(Succeed())
	syncCopy(context.Background(), id)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = staterev.TouchCopy(ctx, pool, id, id, true)
			}
		}
	}()
	DeferCleanup(func() {
		cancel()
		<-done
		_ = staterev.ForgetCopy(context.Background(), pool, id, id)
	})
	return id
}

// syncCopy acks the newest stored revision (both halves) for copy id, if one is stored: the copy applied
// the state that earlier specs left before this spec starts. The suite shares one database, so revisions of
// earlier specs can be older than staterev.LagBound, and a copy that never acked them would lag at once
// (ADR 0132: the bound runs from the oldest revision the copy has not acked).
func syncCopy(ctx context.Context, id string) {
	GinkgoHelper()
	u, err := staterev.Latest(ctx, pool)
	Expect(err).NotTo(HaveOccurred())
	if u == nil {
		return
	}
	for _, h := range []gwv1.Half{gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP} {
		Expect(staterev.Ack(ctx, pool, id, u.Revision, h)).To(Succeed())
	}
}

// keepCopyLive registers a gateway copy by hand and keeps it live (touched every 500 ms) until the spec ends. The
// live window is 16 s (ADR 0132), shorter than a slow spec, so a copy touched once would expire half way. The
// copy starts in sync (syncCopy): it has not acked only the revisions that the spec stores.
func keepCopyLive(copyID, streamID string, servesMCP bool) {
	GinkgoHelper()
	Expect(staterev.TouchCopy(context.Background(), pool, copyID, streamID, servesMCP)).To(Succeed())
	syncCopy(context.Background(), copyID)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_ = staterev.TouchCopy(ctx, pool, copyID, streamID, servesMCP)
			}
		}
	}()
	DeferCleanup(func() {
		cancel()
		<-done
		_ = staterev.ForgetCopy(context.Background(), pool, copyID, streamID)
	})
}
