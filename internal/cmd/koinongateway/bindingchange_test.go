// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// forgeBinding is what an agent's code-host binding gives it: one forge host and the repositories on it.
type forgeBinding struct {
	host  string
	repos []string
}

func (b forgeBinding) allows(t gitTarget) bool {
	return t.host == b.host && slices.Contains(b.repos, t.repo)
}

func (b forgeBinding) targets() []gitTarget {
	out := make([]gitTarget, 0, len(b.repos))
	for _, r := range b.repos {
		out = append(out, gitTarget{b.host, r})
	}
	return out
}

// gitTarget is the repository of a git request.
type gitTarget struct{ host, repo string }

// fakeForge takes a token only for the host and the repositories it was minted for, as GitHub takes an
// installation token. A git request with any other token fails with 401. A request with the query key hold
// waits for release: it is a clone in flight.
type fakeForge struct {
	mu      sync.Mutex
	grants  map[string]forgeBinding // Authorization header -> binding
	entered chan struct{}
	release chan struct{}
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.Host)
	repo, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/acme/"), ".git/")
	f.mu.Lock()
	b, ok := f.grants[r.Header.Get("Authorization")]
	f.mu.Unlock()
	if !ok || !b.allows(gitTarget{host, repo}) {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	}
	if r.URL.Query().Has("hold") {
		signal(f.entered)
		select {
		case <-f.release:
		case <-r.Context().Done():
			return
		}
	}
	_, _ = w.Write([]byte("001e# service=git-upload-pack\n"))
}

// apiEnvelopes is koinon-api's side of the envelope fetch: the envelopes that the stored revisions name. Each
// gateway copy fetches through its own copyFetcher.
type apiEnvelopes struct {
	mu   sync.Mutex
	envs map[gateway.SealedRef][]byte
}

// copyFetcher is one copy's credentialroute client. A fetch that names hold waits for release, so the spec
// can send git requests while the copy fetches a new seal. While fail is set, a fetch that names hold fails,
// as when koinon-api answers with an error.
type copyFetcher struct {
	api     *apiEnvelopes
	hold    gateway.SealedRef
	entered chan struct{}
	release chan struct{}
	fail    atomic.Bool
}

func (f *copyFetcher) Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error) {
	if f.hold != (gateway.SealedRef{}) && slices.Contains(refs, f.hold) {
		if f.fail.Load() {
			return nil, errors.New("koinon-api is not available")
		}
		signal(f.entered)
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	out := map[gateway.SealedRef]credentialroute.FetchResult{}
	for _, r := range refs {
		if b, ok := f.api.envs[r]; ok {
			out[r] = credentialroute.FetchResult{Envelope: b}
		} else {
			out[r] = credentialroute.FetchResult{Err: credentialroute.ErrNotFound}
		}
	}
	return out, nil
}

// signal tells a waiting spec that a held call started. It never blocks: the channel has room for one.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// servedMCP is an MCP half that serves every config: the forge credentials ride on the MCP half's ack.
type servedMCP struct{}

func (servedMCP) ApplyMCP(context.Context, gateway.MCPConfig) (gateway.Revision, error) {
	return "mcp", nil
}

// gitOutcome is what one git request through a gateway copy got.
type gitOutcome struct {
	Copy   string
	Target gitTarget
	Status int
	Reason string // the refusal reason of the gateway, "" when it did not refuse
}

// gatewayCopy is one koinon-gateway copy: its egress listener and its fetcher of sealed credentials.
type gatewayCopy struct {
	name  string
	url   string
	fetch *copyFetcher
}

// bindingChange is the world of one spec: a forge, koinon-api's State stream and envelopes, and two gateway
// copies. The agent's binding goes from before (revision 1, stateA) to after (revision 2, stateB). Copy 1 holds
// its fetch of the new seal until releaseFetch; copy 2 fetches it at once.
type bindingChange struct {
	before, after              forgeBinding
	stateA, stateB             gateway.State
	forge                      *fakeForge
	copies                     []*gatewayCopy
	publish                    func(rev int64, s gateway.State)
	git                        func(ctx context.Context, c *gatewayCopy, t gitTarget, query string) gitOutcome
	releaseFetch, releaseClone func()
	targets, both, onlyAfter   []gitTarget
	onlyBefore                 []gitTarget
}

const (
	bindingOrgID   = "0b9f1a2c-1111-4c2d-8e3f-000000000001"
	bindingAgentID = "0b9f1a2c-2222-4c2d-8e3f-000000000002"
	bindingHost1   = "git.example.test"
	bindingHost2   = "git2.example.test"
)

func newBindingChange(before, after forgeBinding) *bindingChange {
	credName := "org/acme/agent/" + bindingAgentID + "/codehost"
	w := &bindingChange{before: before, after: after}

	// The forge: one TLS server for both hosts.
	set, err := faketls.Make("binding-change-ca", []string{bindingHost1, bindingHost2})
	Expect(err).NotTo(HaveOccurred())
	cert, err := tls.X509KeyPair(set.Cert, set.Key)
	Expect(err).NotTo(HaveOccurred())
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM(set.CA)).To(BeTrue())
	w.forge = &fakeForge{grants: map[string]forgeBinding{}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	up := httptest.NewUnstartedServer(w.forge)
	up.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	up.StartTLS()
	DeferCleanup(up.Close)
	port := up.Listener.Addr().(*net.TCPAddr).Port

	// The reconciler's side: for each binding it mints a token for that scope, seals it to the gateway key and
	// publishes the routes and the credential in one State revision (forgeCredential).
	key, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
	Expect(err).NotTo(HaveOccurred())
	keyring := secretstore.NewRecipientKeyring(key)
	api := &apiEnvelopes{envs: map[gateway.SealedRef][]byte{}}
	state := func(b forgeBinding, token string) (gateway.State, route.Credential) {
		w.forge.mu.Lock()
		w.forge.grants["Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))] = b
		w.forge.mu.Unlock()
		env, err := secretstore.SealV2(key.Public(), forgecredfile.Binding(bindingOrgID, bindingAgentID), []byte(token))
		Expect(err).NotTo(HaveOccurred())
		raw, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		cred := route.Credential{
			Name: credName, Org: "acme", Agent: bindingAgentID, Scheme: route.SchemeBasic, User: "x-access-token",
			OrgID: bindingOrgID, ID: forgecredfile.IDPrefix + bindingAgentID, Hash: forgecredfile.Hash(raw),
		}
		api.mu.Lock()
		api.envs[cred.Ref()] = raw
		api.mu.Unlock()
		var s gateway.State
		for i, repo := range b.repos {
			s.EgressRoutes = append(s.EgressRoutes, route.Route{
				Name: fmt.Sprintf("org/acme/agent/%s/forge-%d", bindingAgentID, i), Class: route.ClassForge, Org: "acme",
				Agent: bindingAgentID, Host: b.host, Port: port, Methods: []string{"GET", "POST"},
				Paths: []string{"/acme/" + repo + ".git/**"}, AnyQuery: true, Credential: credName,
			})
		}
		s.EgressCredentials = []route.Credential{cred}
		return s, cred
	}
	var credA, credB route.Credential
	w.stateA, credA = state(before, "koinon_test_not-a-real-token-forge-before")
	w.stateB, credB = state(after, "koinon_test_not-a-real-token-forge-after")
	Expect(credB.Hash).NotTo(Equal(credA.Hash), "a new scope is a new seal")

	// koinon-api's State stream.
	store := &memStore{}
	w.publish = func(rev int64, s gateway.State) {
		u := staterev.Snapshot(s)
		u.Revision = rev
		store.mu.Lock()
		store.cur = u
		store.mu.Unlock()
	}
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(rw, r.WithContext(podauth.WithIdentity(r.Context(), podauth.Identity{PodUID: fakePodUID})))
		})
	}
	ss, err := stateserver.New(stateserver.Config{Store: store, Auth: auth, PollInterval: 20 * time.Millisecond})
	Expect(err).NotTo(HaveOccurred())
	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() { defer close(srvDone); ss.Run(srvCtx) }()
	apiSrv := httptest.NewServer(ss.Mount()(http.NotFoundHandler()))
	DeferCleanup(func() { apiSrv.CloseClientConnections(); stopSrv(); <-srvDone; apiSrv.Close() })

	actors := fakeactor.NewTable()
	runToken, err := actors.Minter().Mint(actortoken.Actor{Org: "acme", Agent: bindingAgentID, Run: "run-1"}, 0)
	Expect(err).NotTo(HaveOccurred())

	// A gateway copy is assembled as run does it: the credential store, the egress gateway that opens the
	// fetched envelopes, and the State client that fetches before it applies.
	startCopy := func(name string, f *copyFetcher) *gatewayCopy {
		eg, err := egress.New(egress.Options{
			Identifier: actors,
			// Every route host resolves to the fake forge.
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
			},
			RootCAs: roots,
			Log:     slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		var sc atomic.Pointer[stateclient.Client]
		fetched := credfetch.New(credfetch.Config{
			Fetcher: f, Verify: verifyCredential(keyring), RetryTimeout: stateclient.DefaultApplyTimeout,
			Retry: 20 * time.Millisecond,
			OnChange: func() {
				if c := sc.Load(); c != nil {
					c.FaultsChanged()
				}
			},
			Log: slog.New(slog.DiscardHandler),
		})
		eg.SetCredentials(egress.SealedCredentials{Keys: keyring, Envelopes: fetched})
		copyID, err := stateclient.NewCopyID(fakePodUID)
		Expect(err).NotTo(HaveOccurred())
		c, err := stateclient.New(stateclient.Config{
			URL: apiSrv.URL, Token: func() (string, error) { return fakeStreamToken, nil }, CopyID: copyID,
			MCP: servedMCP{}, Egress: &egress.StateRoutes{Gateway: eg},
			Credentials: stateCredentials(fetched, true, true, slog.New(slog.DiscardHandler)),
			MinBackoff:  10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond, ReportInterval: 20 * time.Millisecond,
			Log: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		sc.Store(c)
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { fetched.Run(ctx) })
		wg.Go(func() { _ = c.Run(ctx) })
		gwSrv := httptest.NewServer(eg.Handler())
		DeferCleanup(func() { gwSrv.Close(); cancel(); wg.Wait() })
		return &gatewayCopy{name: name, url: gwSrv.URL, fetch: f}
	}

	w.git = func(ctx context.Context, c *gatewayCopy, t gitTarget, query string) gitOutcome {
		u := c.url + "/egress/" + net.JoinHostPort(t.host, strconv.Itoa(port)) + "/acme/" + t.repo + ".git/info/refs?service=git-upload-pack" + query
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(route.TokenHeader, runToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return gitOutcome{Copy: c.name, Target: t}
		}
		_ = resp.Body.Close()
		return gitOutcome{Copy: c.name, Target: t, Status: resp.StatusCode, Reason: resp.Header.Get(egress.RefusalHeader)}
	}

	for _, b := range []forgeBinding{before, after} {
		for _, t := range b.targets() {
			if slices.Contains(w.targets, t) {
				continue
			}
			w.targets = append(w.targets, t)
			switch {
			case before.allows(t) && after.allows(t):
				w.both = append(w.both, t)
			case before.allows(t):
				w.onlyBefore = append(w.onlyBefore, t)
			default:
				w.onlyAfter = append(w.onlyAfter, t)
			}
		}
	}

	held := &copyFetcher{api: api, hold: credB.Ref(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	w.copies = []*gatewayCopy{startCopy("copy-1", held), startCopy("copy-2", &copyFetcher{api: api})}
	w.releaseFetch, w.releaseClone = sync.OnceFunc(func() { close(held.release) }), sync.OnceFunc(func() { close(w.forge.release) })
	// Runs before the cleanups above: nothing that a spec held stays held.
	DeferCleanup(func() { w.releaseFetch(); w.releaseClone() })
	return w
}

// served polls one git request of the run through copy c.
func (w *bindingChange) served(ctx context.Context, c *gatewayCopy, t gitTarget) func() gitOutcome {
	return func() gitOutcome { return w.git(ctx, c, t, "") }
}

var (
	gitOK = And(HaveField("Status", http.StatusOK), HaveField("Reason", ""))
	// gitNotBound is a request that the binding of the copy's State does not allow: another host, or another path
	// on the host.
	gitNotBound = And(HaveField("Status", http.StatusForbidden),
		HaveField("Reason", BeElementOf(string(route.ReasonNoRoute), string(route.ReasonPath))))
	gitNoCredential = And(HaveField("Status", http.StatusServiceUnavailable),
		HaveField("Reason", string(egress.ReasonNoCredential)))
)

var _ = Describe("koinon-gateway's egress routes when an agent's code-host binding changes during a run (#1404)", func() {
	DescribeTable("serves every git request of the run on every gateway copy, from the State before the change to the State after it",
		func(specCtx SpecContext, before, after forgeBinding) {
			w := newBindingChange(before, after)
			copy1, copy2 := w.copies[0], w.copies[1]

			By("the run works with the first binding on every copy")
			w.publish(1, w.stateA)
			for _, c := range w.copies {
				for _, t := range before.targets() {
					Eventually(w.served(specCtx, c, t), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, "%s, %v", c.name, t)
				}
			}

			By("git requests run on every copy for the whole change")
			var (
				mu       sync.Mutex
				outcomes []gitOutcome
			)
			loadCtx, stopLoad := context.WithCancel(specCtx)
			var load sync.WaitGroup
			for _, c := range w.copies {
				load.Go(func() {
					defer GinkgoRecover()
					for loadCtx.Err() == nil {
						for _, t := range w.targets {
							o := w.git(loadCtx, c, t, "")
							if loadCtx.Err() != nil {
								return
							}
							mu.Lock()
							outcomes = append(outcomes, o)
							mu.Unlock()
						}
					}
				})
			}
			DeferCleanup(func() { stopLoad(); load.Wait() })

			// A clone in flight on copy 1 when the binding changes.
			inFlight := make(chan gitOutcome, 1)
			go func() {
				defer GinkgoRecover()
				inFlight <- w.git(specCtx, copy1, before.targets()[0], "&hold=1")
			}()
			Eventually(w.forge.entered, racescale.D(10*time.Second)).Should(Receive())

			By("the binding changes: the reconciler publishes the new routes and the new seal")
			w.publish(2, w.stateB)
			Eventually(copy1.fetch.entered, racescale.D(10*time.Second)).Should(Receive(), "copy 1 fetches the new seal")
			for _, t := range after.targets() {
				Eventually(w.served(specCtx, copy2, t), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, "copy 2 serves the new binding: %v", t)
			}
			// While copy 1 fetches the new seal, it serves the State before the change with its credential.
			for range 5 {
				for _, t := range before.targets() {
					Expect(w.git(specCtx, copy1, t, "")).To(gitOK, "copy 1 while it fetches: %v", t)
				}
				for _, t := range w.onlyAfter {
					Expect(w.git(specCtx, copy1, t, "")).To(gitNotBound, "copy 1 does not serve the new binding before it holds its seal: %v", t)
				}
			}

			By("copy 1 holds the new seal")
			w.releaseFetch()
			for _, t := range after.targets() {
				Eventually(w.served(specCtx, copy1, t), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, "copy 1 serves the new binding: %v", t)
			}
			w.releaseClone()
			Eventually(inFlight, racescale.D(10*time.Second)).Should(Receive(gitOK), "the clone in flight finishes")
			for _, c := range w.copies {
				for _, t := range w.onlyBefore {
					Expect(w.git(specCtx, c, t, "")).To(gitNotBound, "%s no longer serves the old binding: %v", c.name, t)
				}
			}

			stopLoad()
			load.Wait()
			mu.Lock()
			defer mu.Unlock()
			Expect(outcomes).NotTo(BeEmpty())
			for _, o := range outcomes {
				if slices.Contains(w.both, o.Target) {
					Expect(o).To(gitOK, "a repository of both bindings is never refused")
					continue
				}
				Expect(o).To(Or(gitOK, gitNotBound),
					"a repository of one binding is served, or has no route while the copy serves the other binding; "+
						"no request meets a missing credential (503) or a credential of the other scope (401)")
			}
		},
		Entry("a repository is added", SpecTimeout(60*time.Second),
			forgeBinding{host: bindingHost1, repos: []string{"app"}}, forgeBinding{host: bindingHost1, repos: []string{"app", "lib"}}),
		Entry("the binding moves to another connection on another host", SpecTimeout(60*time.Second),
			forgeBinding{host: bindingHost1, repos: []string{"app"}}, forgeBinding{host: bindingHost2, repos: []string{"app"}}),
	)

	It("refuses the routes of the new binding with 503 credential_unavailable while the fetch of the new seal keeps failing past the fetches again of Sync (the limit of ADR 0097, #1775)", func(specCtx SpecContext) {
		w := newBindingChange(forgeBinding{host: bindingHost1, repos: []string{"app"}}, forgeBinding{host: bindingHost1, repos: []string{"app", "lib"}})
		copy1, copy2 := w.copies[0], w.copies[1]
		app, lib := gitTarget{bindingHost1, "app"}, gitTarget{bindingHost1, "lib"}
		w.publish(1, w.stateA)
		for _, c := range w.copies {
			Eventually(w.served(specCtx, c, app), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, c.name)
		}

		By("koinon-api fails the fetch of the new seal for copy 1")
		copy1.fetch.fail.Store(true)
		w.publish(2, w.stateB)
		Eventually(w.served(specCtx, copy2, lib), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, "copy 2 serves the new binding")
		// Copy 1 fetches again within Sync, a bounded number of times, and then applies the revision also when the
		// fetch failed: the repository of both bindings is refused.
		Eventually(w.served(specCtx, copy1, app), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitNoCredential)
		Expect(w.git(specCtx, copy1, lib, "")).To(gitNoCredential)
		Expect(w.git(specCtx, copy2, app, "")).To(gitOK, "copy 2 is not affected")

		By("the fetch works again: the retry serves the new seal")
		copy1.fetch.fail.Store(false)
		w.releaseFetch()
		for _, t := range []gitTarget{app, lib} {
			Eventually(w.served(specCtx, copy1, t), racescale.D(10*time.Second), 10*time.Millisecond).Should(gitOK, "%v", t)
		}
	}, SpecTimeout(60*time.Second))
})
