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

// maxPageSize is the page size that Substrate coerces a larger value to (ListOptions).
const maxPageSize = 1000

// ListTags lists the tags of an atespace a page at a time, sorted by name so the pages are stable. It honours
// Options.PageSize (at most maxPageSize; none is one page of all) and Options.PageToken, the name of the last tag of
// the page before.
func (s *controlServer) ListTags(_ context.Context, r *ateapiv1.ListTagsRequest) (*ateapiv1.ListTagsResponse, error) {
	c := s.c
	c.count("ListTags")
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for k := range c.tags {
		if k.atespace == r.GetAtespace() && k.name > r.GetOptions().GetPageToken() {
			names = append(names, k.name)
		}
	}
	slices.Sort(names)
	resp := &ateapiv1.ListTagsResponse{}
	if size := int(min(r.GetOptions().GetPageSize(), maxPageSize)); size > 0 && len(names) > size {
		names = names[:size]
		resp.NextPageToken = names[size-1]
	}
	for _, n := range names {
		resp.Tags = append(resp.Tags, proto.Clone(c.tags[key{r.GetAtespace(), n}]).(*ateapiv1.Tag))
	}
	return resp, nil
}

// DeleteTag deletes a tag. Like Substrate v1.0.1 it has no in-use check: it deletes a tag that an actor borrows,
// and that actor loses its home and cannot resume (workflow_tag.go DeleteTag: "do not delete a tag while clones of
// it exist"; the lab, 2026-11-29). The fake marks such an actor (HomeLost); the caller must not delete the tag
// while an actor borrows it (issue #1560).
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
		if ak.atespace == k.atespace && a.sourceTag == k.name && a.borrows() {
			a.homeLost = true
		}
	}
	delete(c.tags, k)
	delete(c.tagAuth, k)
	return proto.Clone(t).(*ateapiv1.Tag), nil
}

// SeedTag adds a tag to an atespace with the given scope, with no source actor. It stands for a tag that an
// earlier release made.
func (c *Cluster) SeedTag(atespace, name string, scope ateapiv1.TagScope) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tags[key{atespace, name}] = &ateapiv1.Tag{
		Metadata: &ateapiv1.ResourceMetadata{Atespace: atespace, Name: name, Uid: c.newUID("tag")},
		Scope:    scope,
	}
}

// Tags are the tag names of an atespace, sorted.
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

// Actors are the actor names of an atespace, sorted, with those that are going away.
func (c *Cluster) Actors(atespace string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for k := range c.actors {
		if k.atespace == atespace {
			out = append(out, k.name)
		}
	}
	slices.Sort(out)
	return out
}

// HasAtespace reports whether the atespace exists.
func (c *Cluster) HasAtespace(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.atespaces[name]
	return ok
}

// HomeLost reports whether the actor borrowed a tag that was deleted before the actor was suspended once: real
// Substrate then collects the snapshot that the actor reads, and the actor cannot resume.
func (c *Cluster) HomeLost(atespace, name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.actors[key{atespace, name}]
	return ok && a.homeLost
}
