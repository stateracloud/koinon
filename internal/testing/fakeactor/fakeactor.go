// SPDX-License-Identifier: Apache-2.0

// Package fakeactor is a test double for the gateway's actor check: a token table that is a
// route.Identifier, and a minter of opaque tokens that the table knows. It checks no signature. The
// check of the real Substrate actor JWT is tested in package actortoken and in the escape suite.
package fakeactor

import (
	"strconv"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/gateway/actortoken"
)

// Table knows the tokens that its minters made.
type Table struct {
	mu     sync.Mutex
	next   int
	actors map[string]actortoken.Actor
}

// NewTable returns an empty table.
func NewTable() *Table { return &Table{actors: map[string]actortoken.Actor{}} }

// Identify returns the actor of a token that the table knows, and actortoken.ErrInvalid for any other.
func (t *Table) Identify(token string) (actortoken.Actor, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a, ok := t.actors[token]
	if !ok {
		return actortoken.Actor{}, actortoken.ErrInvalid
	}
	return a, nil
}

// Minter makes tokens. A minter of a table registers them there; a minter without a table (Foreign)
// makes tokens that no table knows, like a token that another issuer signed.
type Minter struct {
	table *Table
}

// Minter returns a minter whose tokens the table knows.
func (t *Table) Minter() *Minter { return &Minter{table: t} }

// Foreign returns a minter whose tokens the table does not know.
func (t *Table) Foreign() *Minter { return &Minter{} }

// Mint returns a new token for the actor. The lifetime is ignored.
func (m *Minter) Mint(a actortoken.Actor, _ time.Duration) (string, error) {
	if m.table == nil {
		return "foreign-" + a.Org + "-" + a.Agent, nil
	}
	m.table.mu.Lock()
	defer m.table.mu.Unlock()
	m.table.next++
	tok := "fake-" + strconv.Itoa(m.table.next)
	m.table.actors[tok] = a
	return tok, nil
}
