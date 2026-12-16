// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/gatewaytest"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// mcpDriver lets the behaviour suite drive the MCP path alone: it applies the MCP half of a State.
type mcpDriver struct {
	gw     *mcpgateway.Gateway
	actors *keyActors
}

func (d mcpDriver) IssueKey(_ context.Context, a gateway.AgentRef) (gateway.IssuedKey, error) {
	return gateway.NewKey(a)
}

// keyActors stands in for the Substrate actor table (gatewaytest.Env.Bearer): an agent with a key calls with an
// actor token that names its run, as on Agent Substrate, so Koinon's own tool servers get a passport (ADR 0073
// amendment 2026-12-14). The token is good while the last applied State holds the key, so a revoked key still stops
// the agent.
type keyActors struct {
	mu     sync.Mutex
	actors map[string]actortoken.Actor
	keyOf  map[string]string
	live   map[string]bool
}

func (k *keyActors) add(token, keyID string, a actortoken.Actor) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.actors[token], k.keyOf[token] = a, keyID
}

func (k *keyActors) apply(keys []gateway.Key) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.live = map[string]bool{}
	for _, key := range keys {
		k.live[key.ID] = true
	}
}

func (k *keyActors) Identify(token string) (actortoken.Actor, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	a, ok := k.actors[token]
	switch {
	case !ok:
		return actortoken.Actor{}, actortoken.ErrSignature
	case !k.live[k.keyOf[token]]:
		// A revoked key: refused as a token that is not good (401), as a revoked gateway key is.
		return actortoken.Actor{}, actortoken.ErrSignature
	}
	return a, nil
}

// Usage has nothing to read: the MCP path records no model usage.
func (d mcpDriver) Usage() gateway.UsageReader { return gateway.NoUsage{} }

func (d mcpDriver) Apply(ctx context.Context, s gateway.State) (gateway.Revision, error) {
	rev, err := d.gw.ApplyMCP(ctx, s.MCPConfig())
	if err == nil {
		d.actors.apply(s.Keys)
	}
	return rev, err
}

// The MCP cases of the gateway behaviour suite (internal/gateway/gatewaytest), run against the
// in-process MCP path as koinon-gateway serves it. The model path is not served here (issue 279).
var _ = func() bool {
	dir, err := os.MkdirTemp("", "koinon-mcpgateway-behaviour-")
	if err != nil {
		panic(err)
	}
	actors := &keyActors{actors: map[string]actortoken.Actor{}, keyOf: map[string]string{}}
	gatewaytest.RegisterMCP(gatewaytest.Env{
		Name: "koinon-gateway",
		Host: "127.0.0.1",
		// Every file of the MCP cases is an MCP credential: it is sealed to the gateway key, as the reconciler
		// copies it, because the gateway reads no plaintext credential (ADR 0097 12.5 step 3).
		KeyFile: func(name string) string { return sealedPath(dir, name) },
		Bearer: func(k gateway.IssuedKey) string {
			tok, actor := runActor(k.Agent)
			tok += "-" + k.ID
			actors.add(tok, k.ID, actor)
			return tok
		},
		Start: func(_ context.Context, _ []int, files map[string]string, guard gatewaytest.Guard) (*gatewaytest.Gateway, error) {
			for name, content := range files {
				if err := writeSealed(sealedPath(dir, name), content); err != nil {
					return nil, err
				}
			}
			// The guard runs in the process, as in koinon-gateway (ADR 0097 decision 5). No guard is
			// AllowGuard, which serves no org target.
			var logs syncBuffer
			gw := mcpgateway.New(mcpgateway.Options{
				Guard:       guard.Local,
				Credentials: testCredentials,
				Actors:      actors,
				Passports:   &fakePassports{},
				Logger:      slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			})
			mux := http.NewServeMux()
			mux.Handle("/mcp", gw.Handler())
			srv := httptest.NewServer(mux)
			return &gatewaytest.Gateway{
				Driver: mcpDriver{gw: gw, actors: actors},
				URL:    srv.URL,
				Logs:   func(context.Context) string { return logs.String() },
				Stop: func(context.Context) error {
					gw.Drain()
					srv.CloseClientConnections()
					srv.Close()
					return nil
				},
			}, nil
		},
	})
	return true
}()
