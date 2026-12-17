// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
)

// listeners names every listener of koinon-gateway by its field in heldListeners. paths are the paths an actor can
// send to on a listener for actors; nil marks a listener that no actor reaches (a NetworkPolicy or a key keeps
// actors out). A new listener gets a field in heldListeners, so the first spec below fails until it joins this
// table.
type listener struct {
	field string
	addr  func(config) string
	paths []string
}

var listeners = []listener{
	{"main", func(c config) string { return c.listenAddr }, slices.Concat([]string{mcpPath, proberoute.Path}, gateway.RoutePaths())},
	{"egress", func(c config) string { return c.egressAddr }, []string{egress.PathPrefix + "registry.npmjs.org/left-pad"}},
	{"health", func(c config) string { return c.healthAddr }, nil},
	{"metrics", func(c config) string { return c.metricsAddr }, nil},
	{"signIn", func(c config) string { return c.signInAddr }, nil},
}

// servers names the function of each http.Server literal in the non-test files of this package, with the listener
// it serves and its Handler as written. A listener for actors has a handler wrapped in gateway.RefuseUpgrades. The
// metrics listener is served by the metrics package (metrics.Serve and metrics.ServeListener), not by a literal here.
var servers = []struct{ fn, listener, handler string }{
	{"run", "main", "gateway.RefuseUpgrades(mux)"},
	{"serveEgress", "egress", "gateway.RefuseUpgrades(eg.Handler())"},
	{"serveSignIn", "signIn", "h"},
	{"serveHealth", "health", "mux"},
}

var _ = Describe("koinon-gateway: the gateway refuses connection upgrades on every listener for actors", func() {
	It("wraps the handler of each http.Server of a listener for actors, and serves no other listener", func() {
		fset := token.NewFileSet()
		files, err := filepath.Glob("*.go")
		Expect(err).NotTo(HaveOccurred())
		type found struct{ fn, handler string }
		var got []found
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, 0)
			Expect(err).NotTo(HaveOccurred())
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CompositeLit:
						if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Server" && isIdent(sel.X, "http") {
							handler := ""
							for _, e := range n.Elts {
								if kv, ok := e.(*ast.KeyValueExpr); ok && isIdent(kv.Key, "Handler") {
									var b strings.Builder
									Expect(printer.Fprint(&b, fset, kv.Value)).To(Succeed())
									handler = b.String()
								}
							}
							got = append(got, found{fn.Name.Name, handler})
						}
					case *ast.CallExpr:
						// A listener served with the package functions of net/http has no Server literal to check.
						if sel, ok := n.Fun.(*ast.SelectorExpr); ok && isIdent(sel.X, "http") {
							Expect(sel.Sel.Name).NotTo(BeElementOf("Serve", "ServeTLS", "ListenAndServe", "ListenAndServeTLS"),
								"%s: serve a listener with an http.Server literal that is in the table", fset.Position(n.Pos()))
						}
					}
					return true
				})
			}
		}
		var want []found
		for _, s := range servers {
			want = append(want, found{s.fn, s.handler})
			l := slices.IndexFunc(listeners, func(l listener) bool { return l.field == s.listener })
			Expect(l).NotTo(Equal(-1), s.listener)
			if listeners[l].paths != nil {
				Expect(s.handler).To(HavePrefix("gateway.RefuseUpgrades("), "the %s listener is a listener for actors", s.listener)
			}
		}
		Expect(got).To(ConsistOf(want), "each http.Server literal is in the table, with its handler")
	})

	It("names every listener of the process in the table", func() {
		var fields, named []string
		for f := range reflect.TypeFor[heldListeners]().Fields() {
			fields = append(fields, f.Name)
		}
		for _, l := range listeners {
			named = append(named, l.field)
		}
		Expect(named).To(ConsistOf(fields), "every field of heldListeners is a listener, and each one joins the table")
	})

	It("refuses an upgrade on each path of each listener for actors before it goes upstream", func(ctx SpecContext) {
		u := staterev.Snapshot(gateway.State{})
		u.Revision = 1
		hashFile := filepath.Join(GinkgoT().TempDir(), "key.sha256")
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey("koinon_test_not-a-real-key-000000000000000")+"\n"), 0o600)).To(Succeed())
		cfg := loadConfig(stateAPI(&memStore{cur: u}, nil).URL, writeToken())
		cfg.mcpPath, cfg.modelPath, cfg.modelCopies, cfg.drain, cfg.namespace = true, true, 1, time.Second, "koinon"
		cfg.egressProbeKeyHashFile, cfg.signInKeyHashFile = hashFile, hashFile
		cfg.metricsAddr, cfg.egressAddr, cfg.signInAddr = anyPort, anyPort, anyPort
		holdListeners(&cfg)
		startReplica(cfg)

		asks := map[string]http.Header{
			"a websocket upgrade":                  {"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			"an Upgrade header alone":              {"Upgrade": {"h2c"}},
			"the upgrade token in Connection only": {"Connection": {"upgrade"}},
		}
		for _, l := range listeners {
			if l.paths == nil {
				continue
			}
			addr := l.addr(cfg)
			for _, p := range l.paths {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					for name, h := range asks {
						req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+p, nil)
						Expect(err).NotTo(HaveOccurred())
						for k, vs := range h {
							req.Header[k] = vs
						}
						resp, err := http.DefaultClient.Do(req)
						Expect(err).NotTo(HaveOccurred())
						body, err := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						Expect(err).NotTo(HaveOccurred())
						Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), "%s %s %s on the %s listener", name, method, p, l.field)
						Expect(string(body)).To(ContainSubstring(gateway.UpgradeRefused), "%s %s %s on the %s listener", name, method, p, l.field)
					}
				}
			}
		}
	}, SpecTimeout(time.Minute))
})

// isIdent reports whether e is the identifier name.
func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
