// SPDX-License-Identifier: Apache-2.0

package environmentroute_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/environmentroute"
)

// countingDB fails every query and counts them: the specs below must be refused before any row is read.
type countingDB struct{ n atomic.Int32 }

var errNoDB = errors.New("no database in this spec")

func (d *countingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	d.n.Add(1)
	return pgconn.CommandTag{}, errNoDB
}

func (d *countingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.n.Add(1)
	return nil, errNoDB
}

func (d *countingDB) QueryRow(context.Context, string, ...any) pgx.Row {
	d.n.Add(1)
	return errRow{}
}

type errRow struct{}

func (errRow) Scan(...any) error { return errNoDB }

var _ = Describe("the environment route of koinon-gateway (ADR 0129)", func() {
	const (
		token = "koinon_test_not-a-real-token"
		agent = "6f1c1d3e-6a53-4c39-9a52-6b0c6d1f9a01"
	)
	open := func(next http.Handler) http.Handler { return next }
	bearerOnly := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	svc := agentenv.Service{Q: store.New(&countingDB{})}

	It("is never built without a database, a service or an authentication wrapper", func() {
		_, err := environmentroute.NewServer(environmentroute.ServerConfig{Service: svc, Auth: open})
		Expect(err).To(HaveOccurred())
		_, err = environmentroute.NewServer(environmentroute.ServerConfig{DB: &countingDB{}, Auth: open})
		Expect(err).To(HaveOccurred())
		_, err = environmentroute.NewServer(environmentroute.ServerConfig{DB: &countingDB{}, Service: svc})
		Expect(err).To(MatchError(ContainSubstring("never served open")))
	})

	Describe("a request", func() {
		var (
			db     *countingDB
			client func(tok string) *environmentroute.Client
		)
		BeforeEach(func() {
			db = &countingDB{}
			route, err := environmentroute.NewServer(environmentroute.ServerConfig{DB: db, Service: agentenv.Service{Q: store.New(db)}, Auth: bearerOnly})
			Expect(err).NotTo(HaveOccurred())
			passedOn := false
			api := httptest.NewServer(route.Mount()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				passedOn = true
				w.WriteHeader(http.StatusTeapot)
			})))
			DeferCleanup(api.Close)
			DeferCleanup(func() { Expect(passedOn).To(BeFalse(), "the route's paths never reach the next handler") })
			client = func(tok string) *environmentroute.Client {
				c, err := environmentroute.NewClient(environmentroute.ClientConfig{URL: api.URL, Token: func() (string, error) { return tok, nil }})
				Expect(err).NotTo(HaveOccurred())
				return c
			}
		})

		It("without the token is refused before any row is read", func() {
			_, err := client("koinon_test_not-the-token").Request(context.Background(), "acme", agent, []byte(`{"kind":"network","patterns":["*"]}`))
			Expect(err).To(HaveOccurred())
			Expect(db.n.Load()).To(BeZero())
		})

		It("with a bad name or arguments is refused before any row is read", func() {
			ctx := context.Background()
			for _, c := range []struct{ org, agent, args string }{
				{"", agent, `{"kind":"network"}`},
				{strings.Repeat("a", 257), agent, `{"kind":"network"}`},
				{"acme", "not-a-uuid", `{"kind":"network"}`},
				{"acme", agent, `{"kind":"credential"}`},
				{"acme", agent, `{"kind":"network","token":"x"}`},
				{"acme", agent, `not json`},
			} {
				_, err := client(token).Request(ctx, c.org, c.agent, []byte(c.args))
				var ref *environmentroute.Refused
				Expect(errors.As(err, &ref)).To(BeTrue(), "%+v: %v", c, err)
			}
			Expect(db.n.Load()).To(BeZero())
		})

		It("with the token reads the org inside the route, and fails closed when it cannot", func() {
			_, err := client(token).Request(context.Background(), "acme", agent, []byte(`{"kind":"network","patterns":["*"]}`))
			Expect(err).To(HaveOccurred())
			Expect(db.n.Load()).NotTo(BeZero())
		})
	})
})
