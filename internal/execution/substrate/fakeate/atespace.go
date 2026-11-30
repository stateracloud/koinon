// SPDX-License-Identifier: Apache-2.0

package fakeate

import (
	"context"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// DeleteAtespace deletes an empty atespace and its access policy, as real Substrate does (lab proof for issue
// #1548, 2026-11-29): it refuses with FailedPrecondition "is not empty" while the atespace holds an actor, a tag or
// a template (RESTRICT foreign keys), and the access policy goes with the atespace (ON DELETE CASCADE).
func (s *controlServer) DeleteAtespace(_ context.Context, r *ateapiv1.DeleteAtespaceRequest) (*ateapiv1.Atespace, error) {
	c := s.c
	c.count("DeleteAtespace")
	name := r.GetAtespace().GetName()
	c.mu.Lock()
	defer c.mu.Unlock()
	uid, ok := c.atespaces[name]
	if !ok {
		return nil, notFound("atespace", name)
	}
	for _, ks := range [][]key{keysOf(c.actors), keysOf(c.tags), keysOf(c.templates)} {
		if slices.ContainsFunc(ks, func(k key) bool { return k.atespace == name }) {
			return nil, status.Errorf(codes.FailedPrecondition, "Atespace %s is not empty", name)
		}
	}
	delete(c.atespaces, name)
	delete(c.atespacePolicies, name)
	return &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name, Uid: uid}}, nil
}

func keysOf[V any](m map[key]V) []key {
	out := make([]key, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
