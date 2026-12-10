// SPDX-License-Identifier: Apache-2.0

// Package passporttest holds an in-memory key source for the specs of the passport verifier and of its
// callers.
package passporttest

import (
	"context"
	"slices"
	"sync"

	"github.com/stateracloud/koinon/internal/jws"
)

// Keys is a passport.KeySource that holds its keys in memory. It counts its reads, can fail, and can
// hold a read until Unblock. It is safe for concurrent use.
type Keys struct {
	mu      sync.Mutex
	keys    []jws.JWK
	err     error
	panics  bool
	reads   int
	waiting int
	gate    chan struct{} // a read waits for it to close; nil when reads do not wait
}

// NewKeys returns a key source that holds keys.
func NewKeys(keys ...jws.JWK) *Keys { return &Keys{keys: slices.Clone(keys)} }

// Set replaces the keys. Set with no keys empties the source.
func (k *Keys) Set(keys ...jws.JWK) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.keys = slices.Clone(keys)
}

// Fail makes each next read return err. Fail(nil) ends it.
func (k *Keys) Fail(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.err = err
}

// Panic makes each next read panic. Panic(false) ends it.
func (k *Keys) Panic(on bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.panics = on
}

// Block makes each next read wait until Unblock.
func (k *Keys) Block() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gate == nil {
		k.gate = make(chan struct{})
	}
}

// Unblock lets the reads that wait, and the next reads, go on.
func (k *Keys) Unblock() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.gate != nil {
		close(k.gate)
		k.gate = nil
	}
}

// Reads returns how many times PassportKeys was called.
func (k *Keys) Reads() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reads
}

// Waiting returns how many reads wait for Unblock now.
func (k *Keys) Waiting() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.waiting
}

// PassportKeys returns a copy of the keys, or the error of Fail.
func (k *Keys) PassportKeys(ctx context.Context) ([]jws.JWK, error) {
	k.mu.Lock()
	k.reads++
	gate := k.gate
	if gate != nil {
		k.waiting++
		k.mu.Unlock()
		select {
		case <-gate:
		case <-ctx.Done():
		}
		k.mu.Lock()
		k.waiting--
	}
	defer k.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k.panics {
		panic("passporttest: the key source panics")
	}
	if k.err != nil {
		return nil, k.err
	}
	return slices.Clone(k.keys), nil
}
