// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// DeleteTag deletes one tag of an atespace under the borrow rule of [Provisioner.DeleteTags]. A tag that is not
// there is not an error.
func (p *Provisioner) DeleteTag(ctx context.Context, atespace, name string) error {
	got, err := bounded(ctx, func(c context.Context) (*ateapiv1.Tag, error) {
		return p.Control.GetTag(c, &ateapiv1.GetTagRequest{Tag: &ateapiv1.ObjectRef{Atespace: atespace, Name: name}})
	})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read tag %s of atespace %s: %w", name, atespace, err)
	}
	return p.DeleteTags(ctx, atespace, []*ateapiv1.Tag{got})
}

// DeleteTags is the one place in Koinon that deletes a Substrate tag. The rule, from the pinned Substrate
// (v1.0.1, 20778a6d; ateapi workflow_tag.go DeleteTag and actor.go CreateActor): DeleteTag has no in-use check and
// collects the snapshot of the tag, and an actor made from a tag reads that snapshot until its first suspend (the
// snapshot it is born with has owner SNAPSHOT_OWNER_TAG; the first suspend writes one of its own, owner ACTOR).
// So a tag is never deleted while an actor of the atespace has it as source_tag and no snapshot of its own.
// That actor is a borrower: the call fails with [execution.ErrBorrowed] and deletes none of the tags. An actor
// that is being deleted still counts, as the call cannot know that the delete has finished.
//
// A tag whose scope is not the atespace fails the call with [execution.ErrUnproven] before any delete, because
// an actor of another atespace may borrow it and this call lists only the actors of this atespace.
//
// All tags are checked before the first delete, from one listing of the actors. An actor created from a tag after
// that listing is not seen: the caller of a clean-up fences the creators first (ADR 0128 amendment), as Substrate
// accepts the same race itself. A tag that is already gone is not an error.
func (p *Provisioner) DeleteTags(ctx context.Context, atespace string, tags []*ateapiv1.Tag) error {
	if len(tags) == 0 {
		return nil
	}
	for _, t := range tags {
		if t.GetScope() != ateapiv1.TagScope_TAG_SCOPE_ATESPACE {
			return fmt.Errorf("%w: tag %s of atespace %s is not scoped to the atespace and may be borrowed from outside",
				execution.ErrUnproven, t.GetMetadata().GetName(), atespace)
		}
	}
	borrowers, err := p.borrowers(ctx, atespace)
	if err != nil {
		return err
	}
	for _, t := range tags {
		if b := borrowers[tagKey{atespace, t.GetMetadata().GetName()}]; len(b) > 0 {
			return fmt.Errorf("%w: tag %s of atespace %s is borrowed by %s, which was never suspended after it was made",
				execution.ErrBorrowed, t.GetMetadata().GetName(), atespace, strings.Join(b, ", "))
		}
	}
	for _, t := range tags {
		n := t.GetMetadata().GetName()
		if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.Tag, error) {
			return p.Control.DeleteTag(c, &ateapiv1.DeleteTagRequest{Tag: &ateapiv1.ObjectRef{Atespace: atespace, Name: n}})
		}); err != nil && status.Code(err) != codes.NotFound {
			return fmt.Errorf("delete tag %s of atespace %s: %w", n, atespace, err)
		}
	}
	return nil
}

// tagKey names a tag across atespaces: an actor of the atespace may be made from a PUBLISHED tag of another
// atespace, and that tag is not the tag of the same name in this atespace.
type tagKey struct{ atespace, name string }

// borrowers lists every actor of the atespace, all pages, and returns the names of the actors that borrow each
// source tag, keyed by the atespace and name of that tag, sorted. Substrate v1.0.1 requires the atespace of a
// source_tag (apivalidation Actor.SourceTag: RequiredValue) and reads the tag there (actor.go resolveTagSource);
// a ref with no atespace is taken as the atespace of the actor, as a guard.
func (p *Provisioner) borrowers(ctx context.Context, atespace string) (map[tagKey][]string, error) {
	out := map[tagKey][]string{}
	token := ""
	for {
		got, err := bounded(ctx, func(c context.Context) (*ateapiv1.ListActorsResponse, error) {
			return p.Control.ListActors(c, &ateapiv1.ListActorsRequest{Atespace: atespace, Options: &ateapiv1.ListOptions{PageSize: cleanupBatch, PageToken: token}})
		})
		if err != nil {
			return nil, fmt.Errorf("list the actors of atespace %s: %w", atespace, err)
		}
		for _, a := range got.GetActors() {
			src := a.GetSourceTag()
			if src.GetName() == "" || !borrowsSource(a) {
				continue
			}
			k := tagKey{src.GetAtespace(), src.GetName()}
			if k.atespace == "" {
				k.atespace = atespace
			}
			out[k] = append(out[k], a.GetMetadata().GetName())
		}
		if token = got.GetNextPageToken(); token == "" {
			break
		}
	}
	for _, v := range out {
		slices.Sort(v)
	}
	return out, nil
}

// borrowsSource reports whether the actor still reads the snapshot of its source tag: no snapshot of it is owned
// by the actor itself.
func borrowsSource(a *ateapiv1.Actor) bool {
	return !slices.ContainsFunc(a.GetStatus().GetSnapshots(), func(s *ateapiv1.Snapshot) bool {
		return s.GetOwner() == ateapiv1.SnapshotOwner_SNAPSHOT_OWNER_ACTOR
	})
}
