// SPDX-License-Identifier: Apache-2.0

package stateclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

func TestStateClient(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway State client")
}

const token = "koinon_test_not-a-real-token-gateway-0001"

// podUID is the pod of the fake token. A copy id is "<pod UID>-<16 hex>" (podauth.BindCopy, issue 1623).
const (
	podUID   = "00000000-0000-4000-8000-00000000000a"
	copyTest = podUID + "-0000000000000001"
)

// memStore is an in-memory stateserver.Store.
type memStore struct {
	mu   sync.Mutex
	cur  *gwv1.StateUpdate
	acks []ack
	// failAcks makes Ack fail while > 0, counting down.
	failAcks int
	// failReports makes Report fail while > 0; reports counts the calls.
	failReports int
	reports     int
	// faults is the newest fault list of each half that a Report carried.
	faults map[gwv1.Half]staterev.HalfFaults
	// unknownAcks makes Ack answer ErrUnknownRevision (FailedPrecondition on the wire) while > 0.
	unknownAcks int
	// left lists the copies whose last Report said leaving.
	left []string
}

type ack struct {
	copyID string
	rev    int64
	half   gwv1.Half
}

func (m *memStore) publish(rev int64, name string) {
	var s gateway.State
	s.MCP = []gateway.MCPTarget{{Name: name, URL: "http://" + name + "/mcp"}}
	u := staterev.Snapshot(s)
	u.Revision = rev
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cur = u
}

func (m *memStore) Latest(context.Context) (*gwv1.StateUpdate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur, nil
}

func (m *memStore) Ack(_ context.Context, copyID string, rev int64, half gwv1.Half) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unknownAcks > 0 {
		m.unknownAcks--
		return stateserver.ErrUnknownRevision
	}
	if m.failAcks > 0 {
		m.failAcks--
		return errors.New("database unavailable")
	}
	m.acks = append(m.acks, ack{copyID, rev, half})
	return nil
}

// Report stores the acks (one per copy, revision and half) and answers the newest revision. failAcks makes an
// ack fail to store while > 0 (the answer says so), failReports makes the whole call fail.
func (m *memStore) Report(_ context.Context, in staterev.ReportInput) (int64, bool, error) {
	copyID, applied := in.CopyID, in.Applied
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reports++
	for h, hf := range in.Faults {
		if m.faults == nil {
			m.faults = map[gwv1.Half]staterev.HalfFaults{}
		}
		m.faults[h] = hf
	}
	if m.failReports > 0 {
		m.failReports--
		return 0, false, errors.New("database unavailable")
	}
	stored := true
	for h, rev := range applied {
		if m.failAcks > 0 {
			m.failAcks--
			stored = false
			continue
		}
		a := ack{copyID, rev, h}
		if !slices.Contains(m.acks, a) {
			m.acks = append(m.acks, a)
		}
	}
	return m.cur.GetRevision(), stored, nil
}

// Leave records the copy that stopped cleanly (the last Report, with leaving set).
func (m *memStore) Leave(_ context.Context, copyID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.left = append(m.left, copyID)
	return nil
}

func (m *memStore) ackList() []ack {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ack(nil), m.acks...)
}

// applier records what each half was handed, and when, relative to the acks.
type applier struct {
	mu      sync.Mutex
	seen    []string // MCP target names, in order
	err     error
	onApply func()
}

func (a *applier) record(name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.onApply != nil {
		a.onApply()
	}
	if a.err != nil {
		return a.err
	}
	a.seen = append(a.seen, name)
	return nil
}

func (a *applier) names() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

func (a *applier) setErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

type modelApplier struct{ applier }

func (m *modelApplier) ApplyModel(_ context.Context, c gateway.ModelConfig) (gateway.Revision, error) {
	return "m", m.record(modelMarker(c))
}

// modelMarker names a model config by its keys' count, which the fixture does not set: the model half
// carries no MCP target, so the spec checks the MCP half by name and the model half by call count.
func modelMarker(gateway.ModelConfig) string { return "model" }

type mcpApplier struct{ applier }

func (m *mcpApplier) ApplyMCP(_ context.Context, c gateway.MCPConfig) (gateway.Revision, error) {
	return "c", m.record(c.MCP[0].Name)
}

// egressApplier records the org egress routes of each revision.
type egressApplier struct {
	mu     sync.Mutex
	got    [][]route.Route
	creds  [][]route.Credential
	actors [][]gateway.EgressActor
	err    error
}

func (e *egressApplier) ApplyEgress(_ context.Context, st gateway.EgressState) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.got = append(e.got, st.EgressRoutes)
	e.creds = append(e.creds, st.EgressCredentials)
	e.actors = append(e.actors, st.EgressActors)
	return e.err
}

func (e *egressApplier) calls() [][]route.Route {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]route.Route(nil), e.got...)
}

func (m *memStore) faultsOf(h gwv1.Half) []gateway.CredentialFault {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.faults[h].Faults
}

// credSyncer is a stateclient.CredentialSyncer: it records what each revision named and the order against the
// egress apply, and reports the faults that the spec sets.
type credSyncer struct {
	mu     sync.Mutex
	synced [][]gateway.SealedRef
	faults []gateway.CredentialFault
}

func (c *credSyncer) Sync(_ context.Context, refs []gateway.SealedRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.synced = append(c.synced, refs)
}

func (*credSyncer) Activate([]gateway.SealedRef) {}

func (*credSyncer) Serve([]gateway.SealedRef) {}

func (c *credSyncer) Faults() []gateway.CredentialFault {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]gateway.CredentialFault(nil), c.faults...)
}

// cutSyncer is a stateclient.CredentialSyncer whose Sync of a revision that names cut waits until the session
// ends, as a fetch in flight does when its context is cancelled.
type cutSyncer struct {
	credSyncer
	cut     gateway.SealedRef
	entered chan struct{}
}

func (c *cutSyncer) Sync(ctx context.Context, refs []gateway.SealedRef) {
	if slices.Contains(refs, c.cut) {
		c.entered <- struct{}{}
		<-ctx.Done()
	}
}

// holdFetcher is a credfetch.Fetcher that answers from envs (a ref that is not in it is not found) and holds
// the call that names hold: it tells entered and waits for release.
type holdFetcher struct {
	envs    map[gateway.SealedRef][]byte
	hold    gateway.SealedRef
	entered chan struct{}
	release chan struct{}
}

func (f *holdFetcher) Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error) {
	if slices.Contains(refs, f.hold) {
		f.entered <- struct{}{}
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	out := map[gateway.SealedRef]credentialroute.FetchResult{}
	for _, r := range refs {
		if b, ok := f.envs[r]; ok {
			out[r] = credentialroute.FetchResult{Envelope: b}
		} else {
			out[r] = credentialroute.FetchResult{Err: credentialroute.ErrNotFound}
		}
	}
	return out, nil
}

// flakyFetcher is a holdFetcher whose first calls that name fail fail, as when koinon-api answers with an error
// for a moment.
type flakyFetcher struct {
	holdFetcher
	fail     gateway.SealedRef
	mu       sync.Mutex
	failures int
	n        int
}

func (f *flakyFetcher) Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error) {
	f.mu.Lock()
	if slices.Contains(refs, f.fail) && f.failures > 0 {
		f.failures--
		f.n++
		f.mu.Unlock()
		return nil, errors.New("koinon-api is not available")
	}
	f.mu.Unlock()
	return f.holdFetcher.Fetch(ctx, refs)
}

func (f *flakyFetcher) failed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// envelopeAtApply is an egress applier that records, for each apply, whether the store held the envelope of
// every credential that the routes of the revision name.
type envelopeAtApply struct {
	store interface {
		Envelope(gateway.SealedRef) ([]byte, bool)
	}
	mu   sync.Mutex
	held []bool
}

func (e *envelopeAtApply) ApplyEgress(_ context.Context, st gateway.EgressState) error {
	all := true
	for _, c := range st.EgressCredentials {
		_, ok := e.store.Envelope(c.Ref())
		all = all && ok
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.held = append(e.held, all)
	return nil
}

func (e *envelopeAtApply) heldAt() []bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]bool(nil), e.held...)
}

func (m *memStore) publishEgress(rev int64, name string, routes []route.Route, creds ...route.Credential) {
	var s gateway.State
	s.MCP = []gateway.MCPTarget{{Name: name, URL: "http://" + name + "/mcp"}}
	s.EgressRoutes = routes
	s.EgressCredentials = creds
	m.publishState(rev, s)
}

func (m *memStore) publishState(rev int64, s gateway.State) {
	u := staterev.Snapshot(s)
	u.Revision = rev
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cur = u
}

var _ = Describe("the gateway State client", func() {
	var (
		st     *memStore
		ts     *httptest.Server
		model  *modelApplier
		mcp    *mcpApplier
		cancel context.CancelFunc
		done   chan error
		// reviewDown makes the auth answer 503, as podauth.Middleware does when the TokenReview call fails.
		reviewDown atomic.Bool
	)

	start := func(poll time.Duration) {
		st = &memStore{}
		reviewDown.Store(false)
		srv, err := stateserver.New(stateserver.Config{
			Store: st, PollInterval: poll,
			Auth: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if reviewDown.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+token {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					// What podauth.Middleware does after TokenReview: the call is the pod podUID.
					next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), podauth.Identity{PodUID: podUID})))
				})
			},
		})
		Expect(err).NotTo(HaveOccurred())
		srvCtx, stopSrv := context.WithCancel(context.Background())
		srvDone := make(chan struct{})
		go func() { defer close(srvDone); srv.Run(srvCtx) }()
		ts = httptest.NewServer(srv.Mount()(http.NotFoundHandler()))
		DeferCleanup(func() { ts.CloseClientConnections(); stopSrv(); <-srvDone; ts.Close() })
		model, mcp = &modelApplier{}, &mcpApplier{}
	}

	var egress stateclient.EgressApplier
	BeforeEach(func() { egress = nil })

	run := func(m *stateclient.Metrics) {
		c, err := stateclient.New(stateclient.Config{
			URL: ts.URL, Token: func() (string, error) { return token, nil }, CopyID: copyTest,
			Model: model, MCP: mcp, Egress: egress, MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, Metrics: m,
			ReportInterval: 20 * time.Millisecond,
		})
		Expect(err).NotTo(HaveOccurred())
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		done = make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		DeferCleanup(func() { cancel(); Eventually(done).Should(Receive()) })
	}

	// runClient starts a client like run does, with tune applied to its config, and returns it.
	runClient := func(tune func(*stateclient.Config)) *stateclient.Client {
		cfg := stateclient.Config{
			URL: ts.URL, Token: func() (string, error) { return token, nil }, CopyID: copyTest,
			Model: model, MCP: mcp, Egress: egress, MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
			ReportInterval: 20 * time.Millisecond,
		}
		tune(&cfg)
		c, err := stateclient.New(cfg)
		Expect(err).NotTo(HaveOccurred())
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		done = make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		DeferCleanup(func() { cancel(); Eventually(done).Should(Receive()) })
		return c
	}

	acked := func(rev int64, h gwv1.Half) func() bool {
		return func() bool {
			for _, a := range st.ackList() {
				if a.rev == rev && a.half == h && a.copyID == copyTest {
					return true
				}
			}
			return false
		}
	}

	Context("the org egress routes (#1086 part B)", func() {
		forgeRoute := route.Route{
			Name: "org/acme/agent/a1/forge-0-0", Class: route.ClassForge, Org: "acme", Agent: "a1", Host: "github.com",
			Methods: []string{"GET"}, Paths: []string{"/acme/app.git/info/refs"}, QueryValues: map[string]string{"service": "git-upload-pack"},
			AnyQuery: true, Credential: "org/acme/agent/a1/codehost",
		}

		It("applies them on each revision, with no ack half of their own", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{}
			egress = eg
			cred := route.Credential{
				Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1", Hash: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				Scheme: route.SchemeBasic, User: "x-access-token",
			}
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, cred)
			m := stateclient.NewMetrics(nil)
			run(m)
			Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(eg.calls).Should(HaveLen(1))
			Expect(eg.calls()[0]).To(Equal([]route.Route{forgeRoute}))
			eg.mu.Lock()
			Expect(eg.creds[0]).To(Equal([]route.Credential{cred}))
			eg.mu.Unlock()
			for _, a := range st.ackList() {
				Expect(a.half).To(BeElementOf(gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP))
			}

			// A revision without org routes removes them.
			st.publishEgress(4, "docs", nil)
			Eventually(eg.calls, 10*time.Second, 10*time.Millisecond).Should(HaveLen(2))
			Expect(eg.calls()[1]).To(BeEmpty())
			Expect(testutil.ToFloat64(m.Applied.WithLabelValues("egress", "ok"))).To(Equal(2.0))
		})

		It("fetches the sealed credentials of a revision before it applies it, and reports their faults with the MCP half (slice 1d of #1610)", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{}
			egress = eg
			cs := &credSyncer{faults: []gateway.CredentialFault{{ID: "forge-a1", Hash: "sha256:" + strings.Repeat("0", 64), Reason: gateway.FaultNotFound}}}
			cred := route.Credential{
				Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1",
				Hash: "sha256:" + strings.Repeat("0", 64), Scheme: route.SchemeBasic, User: "x-access-token",
			}
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, cred)
			runClient(func(cfg *stateclient.Config) { cfg.Credentials = cs })
			Eventually(eg.calls, 10*time.Second, 10*time.Millisecond).Should(HaveLen(1))
			cs.mu.Lock()
			Expect(cs.synced).NotTo(BeEmpty())
			Expect(cs.synced[0]).To(Equal([]gateway.SealedRef{cred.Ref()}))
			cs.mu.Unlock()
			Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(func() []gateway.CredentialFault { return st.faultsOf(gwv1.Half_HALF_MCP) }, 10*time.Second, 10*time.Millisecond).
				Should(Equal(cs.faults))
			Expect(st.faultsOf(gwv1.Half_HALF_MODEL)).To(BeEmpty(), "the model half has no forge credential")
		})

		It("keeps the envelope and the faults of the applied revision while a rotated credential is fetched (slice 1d of #1610)", func() {
			start(20 * time.Millisecond)
			egress = &egressApplier{}
			hash := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
			credA := route.Credential{
				Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1",
				Hash: hash("a"), Scheme: route.SchemeBasic, User: "x-access-token",
			}
			credM := credA
			credM.Name, credM.Agent, credM.ID, credM.Hash = "org/acme/agent/m1/codehost", "m1", "forge-m1", hash("b")
			credA2 := credA
			credA2.Hash = hash("c")
			// Revision 3 names a1 and m1 (not stored: a fault); revision 4 rotates a1 and drops m1.
			fe := &holdFetcher{
				envs: map[gateway.SealedRef][]byte{credA.Ref(): []byte("ea"), credA2.Ref(): []byte("ea2")},
				hold: credA2.Ref(), entered: make(chan struct{}), release: make(chan struct{}),
			}
			var c atomic.Pointer[stateclient.Client]
			store := credfetch.New(credfetch.Config{
				Fetcher: fe, Verify: func(gateway.SealedRef, []byte) gateway.FaultReason { return "" },
				OnChange: func() {
					if cl := c.Load(); cl != nil {
						cl.FaultsChanged()
					}
				},
			})
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, credA, credM)
			c.Store(runClient(func(cfg *stateclient.Config) { cfg.Credentials = store }))
			faultM := []gateway.CredentialFault{{ID: credM.ID, Hash: credM.Hash, Reason: gateway.FaultNotFound}}
			reported := func() staterev.HalfFaults {
				st.mu.Lock()
				defer st.mu.Unlock()
				return st.faults[gwv1.Half_HALF_MCP]
			}
			Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(reported, 10*time.Second, 10*time.Millisecond).Should(And(
				HaveField("Revision", int64(3)), HaveField("Faults", Equal(faultM))))

			st.publishEgress(4, "docs", []route.Route{forgeRoute}, credA2)
			Eventually(fe.entered, 10*time.Second).Should(Receive()) // the fetch of revision 4 is in flight
			_, ok := store.Envelope(credA.Ref())
			Expect(ok).To(BeTrue(), "the routes of revision 3 still name the old seal")
			st.mu.Lock()
			seen := st.reports
			st.mu.Unlock()
			Eventually(func() int { st.mu.Lock(); defer st.mu.Unlock(); return st.reports }, 10*time.Second, 10*time.Millisecond).
				Should(BeNumerically(">=", seen+2))
			Expect(reported()).To(And(HaveField("Revision", int64(3)), HaveField("Faults", Equal(faultM))),
				"a Report pairs revision 3 with the faults of revision 3 while revision 4 is fetched")

			close(fe.release)
			Eventually(acked(4, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(reported, 10*time.Second, 10*time.Millisecond).Should(And(
				HaveField("Revision", int64(4)), HaveField("Faults", BeEmpty())))
			_, ok = store.Envelope(credA.Ref())
			Expect(ok).To(BeFalse(), "revision 4 is applied: the old seal goes")
			_, ok = store.Envelope(credA2.Ref())
			Expect(ok).To(BeTrue())
		})

		It("keeps the envelopes that the egress routes serve when the MCP half of their revision failed (#1404)", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{}
			egress = eg
			hash := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
			cred := func(h string) route.Credential {
				return route.Credential{
					Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1",
					Hash: hash(h), Scheme: route.SchemeBasic, User: "x-access-token",
				}
			}
			credA, credA2, credA3 := cred("a"), cred("b"), cred("c")
			fe := &holdFetcher{
				envs: map[gateway.SealedRef][]byte{credA.Ref(): []byte("ea"), credA2.Ref(): []byte("ea2"), credA3.Ref(): []byte("ea3")},
				hold: credA3.Ref(), entered: make(chan struct{}), release: make(chan struct{}),
			}
			store := credfetch.New(credfetch.Config{
				Fetcher: fe, Verify: func(gateway.SealedRef, []byte) gateway.FaultReason { return "" },
			})
			lastCreds := func() []route.Credential {
				eg.mu.Lock()
				defer eg.mu.Unlock()
				if len(eg.creds) == 0 {
					return nil
				}
				return eg.creds[len(eg.creds)-1]
			}
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, credA)
			runClient(func(cfg *stateclient.Config) { cfg.Credentials = store })
			Eventually(acked(3, gwv1.Half_HALF_MCP), racescale.D(10*time.Second), 10*time.Millisecond).Should(BeTrue())

			// Revision 4 rotates the credential. Its egress routes are installed, but its MCP half fails, so the
			// fault list still describes revision 3.
			mcp.setErr(errors.New("the MCP half cannot apply"))
			st.publishEgress(4, "docs", []route.Route{forgeRoute}, credA2)
			Eventually(lastCreds, racescale.D(10*time.Second), 10*time.Millisecond).Should(Equal([]route.Credential{credA2}))
			_, ok := store.Envelope(credA2.Ref())
			Expect(ok).To(BeTrue())

			// Revision 5 arrives; while its credential is fetched, the egress routes of revision 4 still serve.
			st.publishEgress(5, "docs", []route.Route{forgeRoute}, credA3)
			Eventually(fe.entered, racescale.D(10*time.Second)).Should(Receive())
			_, ok = store.Envelope(credA2.Ref())
			Expect(ok).To(BeTrue(), "the egress routes of revision 4 still name this envelope")

			mcp.setErr(nil)
			close(fe.release)
			Eventually(acked(5, gwv1.Half_HALF_MCP), racescale.D(10*time.Second), 10*time.Millisecond).Should(BeTrue())
			_, ok = store.Envelope(credA2.Ref())
			Expect(ok).To(BeFalse(), "revision 5 is served: the envelope of revision 4 goes")
		})

		It("fetches a new seal again within the apply when its first fetch fails, so the routes of the revision are installed with its envelope held (#1775)", func() {
			start(20 * time.Millisecond)
			hash := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
			credA := route.Credential{
				Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1",
				Hash: hash("a"), Scheme: route.SchemeBasic, User: "x-access-token",
			}
			credB := credA
			credB.Hash = hash("b")
			fe := &flakyFetcher{
				holdFetcher: holdFetcher{envs: map[gateway.SealedRef][]byte{credA.Ref(): []byte("ea"), credB.Ref(): []byte("eb")}},
				fail:        credB.Ref(), failures: 1,
			}
			store := credfetch.New(credfetch.Config{
				Fetcher: fe, Verify: func(gateway.SealedRef, []byte) gateway.FaultReason { return "" },
			})
			eg := &envelopeAtApply{store: store}
			egress = eg
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, credA)
			runClient(func(cfg *stateclient.Config) { cfg.Credentials = store })
			Eventually(acked(3, gwv1.Half_HALF_MCP), racescale.D(10*time.Second), 10*time.Millisecond).Should(BeTrue())

			By("koinon-api fails the first fetch of the new seal")
			st.publishEgress(4, "docs", []route.Route{forgeRoute}, credB)
			Eventually(acked(4, gwv1.Half_HALF_MCP), racescale.D(10*time.Second), 10*time.Millisecond).Should(BeTrue())
			Expect(fe.failed()).To(Equal(1), "the first fetch of the new seal failed")
			Expect(len(eg.heldAt())).To(BeNumerically(">=", 2))
			Expect(eg.heldAt()).To(HaveEach(BeTrue()),
				"each revision's routes are installed when the envelope they name is held: no request meets a missing credential")
			Expect(store.Faults()).To(BeEmpty())
		})

		It("applies nothing of a revision whose credential fetch the end of the session cut short (#1404)", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{}
			egress = eg
			credA := route.Credential{
				Name: "org/acme/agent/a1/codehost", Org: "acme", Agent: "a1", OrgID: "org-1", ID: "forge-a1",
				Hash: "sha256:" + strings.Repeat("a", 64), Scheme: route.SchemeBasic, User: "x-access-token",
			}
			credB := credA
			credB.Hash = "sha256:" + strings.Repeat("b", 64)
			cs := &cutSyncer{cut: credB.Ref(), entered: make(chan struct{})}
			st.publishEgress(3, "wiki", []route.Route{forgeRoute}, credA)
			runClient(func(cfg *stateclient.Config) { cfg.Credentials = cs })
			Eventually(eg.calls, racescale.D(10*time.Second), 10*time.Millisecond).Should(HaveLen(1))

			// The session ends while the copy fetches the credential of revision 4 (here: the copy stops).
			st.publishEgress(4, "docs", []route.Route{forgeRoute}, credB)
			Eventually(cs.entered, racescale.D(10*time.Second)).Should(Receive())
			cancel()
			Eventually(done, racescale.D(10*time.Second)).Should(Receive())
			done <- nil // the cleanup of runClient waits for it too
			Expect(eg.calls()).To(HaveLen(1), "the routes of revision 4 are not installed without their credential")
			Expect(mcp.names()).NotTo(ContainElement("docs"))
		})

		It("carries the Substrate actors of a revision to the egress applier (issue #1386)", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{}
			egress = eg
			actor := gateway.EgressActor{Atespace: "ws-acme", Name: "ka-acme-0a1b2c3d", UID: "uid-1", Org: "acme", Agent: "a1"}
			var s gateway.State
			s.MCP = []gateway.MCPTarget{{Name: "wiki", URL: "http://wiki/mcp"}}
			s.EgressActors = []gateway.EgressActor{actor}
			st.publishState(3, s)
			run(stateclient.NewMetrics(nil))
			Eventually(eg.calls, 10*time.Second, 10*time.Millisecond).Should(HaveLen(1))
			eg.mu.Lock()
			defer eg.mu.Unlock()
			Expect(eg.actors[0]).To(Equal([]gateway.EgressActor{actor}))
		})

		It("counts a revision that names a CA bundle it does not hold as a failed egress apply (issue #1786)", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{} // the applier accepts the set: the decode fault alone fails the half
			egress = eg
			r := forgeRoute
			r.CABundle = "-----BEGIN CERTIFICATE-----\nkoinon-test-not-a-real-cert\n-----END CERTIFICATE-----\n"
			st.publishEgress(6, "wiki", []route.Route{r})
			st.mu.Lock()
			st.cur.Egress.CaBundles = nil
			st.mu.Unlock()
			m := stateclient.NewMetrics(nil)
			run(m)
			Eventually(eg.calls, 10*time.Second, 10*time.Millisecond).Should(HaveLen(1))
			Expect(eg.calls()[0]).To(HaveLen(1), "the route is kept, closed")
			Eventually(func() float64 { return testutil.ToFloat64(m.Applied.WithLabelValues("egress", "failed")) }).Should(Equal(1.0))
			Expect(testutil.ToFloat64(m.Applied.WithLabelValues("egress", "ok"))).To(BeZero())
		})

		It("counts a refused set and still applies and acks the halves", func() {
			start(20 * time.Millisecond)
			eg := &egressApplier{err: errors.New("egress: the org routes: bad")}
			egress = eg
			st.publishEgress(5, "wiki", []route.Route{forgeRoute})
			m := stateclient.NewMetrics(nil)
			run(m)
			Eventually(acked(5, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(acked(5, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
			Eventually(func() float64 { return testutil.ToFloat64(m.Applied.WithLabelValues("egress", "failed")) }).Should(Equal(1.0))
			// The session does not end: no reconnect re-applies the same revision.
			Consistently(eg.calls, 200*time.Millisecond, 20*time.Millisecond).Should(HaveLen(1))
			Expect(mcp.names()).To(Equal([]string{"wiki"}))
		})
	})

	It("applies each half of the newest revision, then acks each half", func() {
		start(20 * time.Millisecond)
		st.publish(3, "wiki")
		var order []string
		var mu sync.Mutex
		note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
		model.onApply = func() { note("apply-model") }
		mcp.onApply = func() { note("apply-mcp") }
		run(nil)

		Eventually(acked(3, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()).To(Equal([]string{"wiki"}))
		Expect(model.names()).To(HaveLen(1))
		mu.Lock()
		Expect(order).To(ConsistOf("apply-model", "apply-mcp"))
		mu.Unlock()

		st.publish(4, "docs")
		Eventually(acked(4, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()).To(Equal([]string{"wiki", "docs"}))
	})

	It("acks only the half that applied", func() {
		start(20 * time.Millisecond)
		st.publish(1, "wiki")
		model.setErr(errors.New("limit: USD budget limits support at most 9 fractional digits"))
		m := stateclient.NewMetrics(nil)
		run(m)

		Eventually(acked(1, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Consistently(acked(1, gwv1.Half_HALF_MODEL), 300*time.Millisecond, 20*time.Millisecond).Should(BeFalse())
		Expect(testutil.ToFloat64(m.Applied.WithLabelValues("model", "failed"))).To(BeNumerically(">=", 1))
		Expect(testutil.ToFloat64(m.Applied.WithLabelValues("mcp", "ok"))).To(Equal(1.0))
	})

	It("backs off while an apply keeps failing instead of reconnecting at the minimum interval", func() {
		start(20 * time.Millisecond)
		st.publish(1, "wiki")
		model.setErr(errors.New("gateway admin endpoint unreachable"))
		m := stateclient.NewMetrics(nil)
		run(m)

		time.Sleep(600 * time.Millisecond)
		// Backoff 10, 20, 40, 50, 50 ms (with jitter) gives about 10 attempts in 600 ms; a backoff
		// stuck at the 10 ms minimum would give 50 or more.
		failed := testutil.ToFloat64(m.Applied.WithLabelValues("model", "failed"))
		Expect(failed).To(BeNumerically(">=", 2))
		Expect(failed).To(BeNumerically("<", 25))
	})

	It("makes a copy ready by its report only: it is current once it applied the newest revision, and stays so while the stream is silent (#1610)", func() {
		start(20 * time.Millisecond)
		st.publish(3, "wiki")
		st.failReports = 1 << 20 // no Report confirms until the assertion below ran
		c := runClient(func(cfg *stateclient.Config) {})
		Expect(c.Current()).NotTo(Succeed(), "before the first confirmation")
		st.mu.Lock()
		st.failReports = 0
		st.mu.Unlock()
		Eventually(c.Current, 10*time.Second, 10*time.Millisecond).Should(Succeed())
		Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		// No revision for a while: the reports keep the lease, the stream is not what readiness follows.
		Consistently(c.Current, 300*time.Millisecond, 10*time.Millisecond).Should(Succeed())
	})

	It("stores a lost ack with the next report, without a new session (#1610)", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		st.failAcks = 3 // three acks are not stored
		m := stateclient.NewMetrics(nil)
		run(m)
		Eventually(acked(1, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(acked(1, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()).To(Equal([]string{"one"}), "applied once")
		Expect(testutil.ToFloat64(m.AckFailures)).To(BeNumerically(">=", 1))
		Expect(testutil.ToFloat64(m.Connects.WithLabelValues("established"))).To(Equal(1.0), "an ack does not end the session")
	})

	It("keeps its stream session when its reports fail, and is ready again after they recover (#1610)", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		st.failReports = 1 << 20
		m := stateclient.NewMetrics(nil)
		var mu sync.Mutex
		clock := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); clock = clock.Add(d) }
		c := runClient(func(cfg *stateclient.Config) { cfg.Metrics, cfg.Now = m, now })
		Eventually(func() int { mcp.mu.Lock(); defer mcp.mu.Unlock(); return len(mcp.seen) }, 10*time.Second, 10*time.Millisecond).Should(Equal(1))
		Expect(c.Current()).NotTo(Succeed(), "no report was answered")
		st.mu.Lock()
		st.failReports = 0
		st.mu.Unlock()
		Eventually(c.Current, 10*time.Second, 10*time.Millisecond).Should(Succeed())
		st.mu.Lock()
		st.failReports = 1 << 20
		st.mu.Unlock()
		time.Sleep(100 * time.Millisecond) // a report in flight finishes first
		advance(staterev.CopyFreshFor)
		Eventually(c.Current, 10*time.Second, 10*time.Millisecond).ShouldNot(Succeed(), "the lease ran out and no report renewed it")
		Expect(testutil.ToFloat64(m.Connects.WithLabelValues("established"))).To(Equal(1.0), "the stream was not the cause")
	})

	It("retries a half whose apply failed, without a new publish", func() {
		start(20 * time.Millisecond)
		st.publish(5, "wiki")
		model.setErr(errors.New("gateway admin endpoint unreachable"))
		calls := 0
		model.onApply = func() { // runs under the applier lock, before the error check: the second call succeeds
			if calls++; calls == 2 {
				model.err = nil
			}
		}
		m := stateclient.NewMetrics(nil)
		run(m)

		Eventually(acked(5, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(acked(5, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(testutil.ToFloat64(m.Applied.WithLabelValues("model", "failed"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(m.Applied.WithLabelValues("model", "ok"))).To(Equal(1.0))
		Expect(mcp.names()).To(Equal([]string{"wiki"}), "the half that applied is not applied again")
	})

	It("reconnects after a drop and gets the newest revision, not the ones it missed", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		m := stateclient.NewMetrics(nil)
		run(m)
		Eventually(acked(1, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())

		// Revisions 2 and 3 appear while the connection is cut; only 3 may be applied.
		st.publish(2, "two")
		st.publish(3, "three")
		ts.CloseClientConnections()
		Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()[len(mcp.names())-1]).To(Equal("three"))
		Expect(testutil.ToFloat64(m.Connects.WithLabelValues("established"))).To(BeNumerically(">=", 1))
	})

	It("does not re-apply a revision it already serves when it reconnects", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		run(nil)
		Eventually(acked(1, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		ts.CloseClientConnections()
		st.publish(2, "two")
		Eventually(acked(2, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()).To(Equal([]string{"one", "two"}))
	})

	It("follows a lower revision after a database restore: applies both halves again and acks it", func() {
		start(20 * time.Millisecond)
		st.publish(5, "five")
		run(nil)
		Eventually(acked(5, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(acked(5, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())

		st.publish(3, "three") // the restored database's newest revision
		Eventually(acked(3, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(acked(3, gwv1.Half_HALF_MODEL), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Expect(mcp.names()).To(Equal([]string{"five", "three"}))
		Expect(model.names()).To(HaveLen(2))
	})

	It("keeps retrying while the server is down", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		url := ts.URL
		ts.CloseClientConnections()
		ts.Close()
		m := stateclient.NewMetrics(nil)
		c, err := stateclient.New(stateclient.Config{
			URL: url, Token: func() (string, error) { return token, nil }, CopyID: copyTest,
			MCP: mcp, MinBackoff: 5 * time.Millisecond, MaxBackoff: 10 * time.Millisecond, Metrics: m,
		})
		Expect(err).NotTo(HaveOccurred())
		ctx, stop := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer stop()
		Expect(c.Run(ctx)).To(MatchError(context.DeadlineExceeded))
		Expect(testutil.ToFloat64(m.Connects.WithLabelValues("failed"))).To(BeNumerically(">", 2))
	})

	It("retries with its backoff while the token review answers 503, and recovers without a restart (issue 1623)", func() {
		start(20 * time.Millisecond)
		st.publish(1, "one")
		reviewDown.Store(true)
		m := stateclient.NewMetrics(nil)
		c := runClient(func(cfg *stateclient.Config) { cfg.Metrics = m })
		Eventually(func() float64 { return testutil.ToFloat64(m.Connects.WithLabelValues("failed")) }, 10*time.Second, 10*time.Millisecond).
			Should(BeNumerically(">", 2), "the stream keeps reconnecting")
		Eventually(func() float64 { return testutil.ToFloat64(m.Reports.WithLabelValues("failed")) }, 10*time.Second, 10*time.Millisecond).
			Should(BeNumerically(">", 1), "the reports keep coming")
		Expect(c.Current()).NotTo(Succeed())
		reviewDown.Store(false)
		Eventually(acked(1, gwv1.Half_HALF_MCP), 10*time.Second, 10*time.Millisecond).Should(BeTrue())
		Eventually(c.Current, 10*time.Second, 10*time.Millisecond).Should(Succeed())
		Expect(done).NotTo(Receive(), "Run did not end on the 503")
	})

	It("refuses a configuration that could not work", func() {
		_, err := stateclient.New(stateclient.Config{URL: "http://x", Token: func() (string, error) { return token, nil }, CopyID: "c"})
		Expect(err).To(HaveOccurred(), "no half to serve")
		id, err := stateclient.NewCopyID("pod-uid")
		Expect(err).NotTo(HaveOccurred())
		id2, _ := stateclient.NewCopyID("pod-uid")
		Expect(id).NotTo(Equal(id2), "a boot nonce makes each incarnation's id its own")

		// A base that would be cut inside a multi-byte rune is cut before it.
		long := strings.Repeat("a", 235) + strings.Repeat("é", 10) // byte 236 is the second byte of an é
		id, err = stateclient.NewCopyID(long)
		Expect(err).NotTo(HaveOccurred())
		Expect(utf8.ValidString(id)).To(BeTrue())
		Expect(len(id)).To(BeNumerically("<=", stateserver.MaxCopyIDLen))
		Expect(id).To(HavePrefix(strings.Repeat("a", 235) + "-"))
	})
})
