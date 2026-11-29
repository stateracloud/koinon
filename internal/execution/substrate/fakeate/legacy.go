// SPDX-License-Identifier: Apache-2.0

package fakeate

import (
	"context"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// The delete calls of an atespace's teardown, as real Substrate answers them (lab proof for issue #1548,
// 2026-11-29): DeleteAtespace refuses with FailedPrecondition "is not empty" while the atespace holds an actor, a
// tag or a template (RESTRICT foreign keys); DeleteTag does not refuse a tag that an actor still borrows (the actor
// then loses its home); the access policy goes with the atespace (ON DELETE CASCADE).

// ListTags lists the tags of an atespace in one page.
func (s *controlServer) ListTags(_ context.Context, r *ateapiv1.ListTagsRequest) (*ateapiv1.ListTagsResponse, error) {
	c := s.c
	c.count("ListTags")
	c.mu.Lock()
	defer c.mu.Unlock()
	resp := &ateapiv1.ListTagsResponse{}
	for k, t := range c.tags {
		if r.GetAtespace() == "" || k.atespace == r.GetAtespace() {
			resp.Tags = append(resp.Tags, proto.Clone(t).(*ateapiv1.Tag))
		}
	}
	return resp, nil
}

// DeleteTag deletes a tag. Like Substrate it does not refuse a tag that an actor borrows.
func (s *controlServer) DeleteTag(_ context.Context, r *ateapiv1.DeleteTagRequest) (*ateapiv1.Tag, error) {
	c := s.c
	c.count("DeleteTag")
	k := key{r.GetTag().GetAtespace(), r.GetTag().GetName()}
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tags[k]
	if !ok {
		return nil, notFound("tag", k.name)
	}
	for ak, a := range c.actors {
		if ak.atespace == k.atespace && a.sourceTag == k.name {
			c.borrowedTagDeletes++
		}
	}
	delete(c.tags, k)
	delete(c.tagAuth, k)
	c.deletes = append(c.deletes, "tag/"+k.name)
	return proto.Clone(t).(*ateapiv1.Tag), nil
}

// DeleteAtespace deletes an empty atespace and its access policy.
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
	c.deletes = append(c.deletes, "atespace/"+name)
	return &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name, Uid: uid}}, nil
}

func keysOf[V any](m map[key]V) []key {
	out := make([]key, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Deletes is the order of the delete calls the cluster served for actors, tags, templates and atespaces, as
// "actor/<name>", "tag/<name>", "template/<name>" and "atespace/<name>".
func (c *Cluster) Deletes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.deletes)
}

// BorrowedTagDeletes counts the DeleteTag calls on a tag that an actor still borrowed. Substrate allows them and
// the actor loses its home, so a caller must never make one.
func (c *Cluster) BorrowedTagDeletes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.borrowedTagDeletes
}

// HasAtespace reports whether the atespace exists.
func (c *Cluster) HasAtespace(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.atespaces[name]
	return ok
}

// Tags lists the names of an atespace's tags in name order.
func (c *Cluster) Tags(atespace string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for k := range c.tags {
		if k.atespace == atespace {
			out = append(out, k.name)
		}
	}
	slices.Sort(out)
	return out
}
