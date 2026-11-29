// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"context"
	"fmt"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// listPages bounds the pages one list call reads, so a misbehaving server cannot hold a call forever.
const listPages = 100

// CleanupLegacyAtespace removes an org atespace of the form that was used before issue #1548 ("kw-" and 16 hex
// characters, [execution.IsLegacyWorkspaceName]). It is the one call of the provisioner that deletes. It takes no
// other name: an atespace of the current form is never deleted here.
//
// It deletes only when the atespace's access policy proves that this install owns it: the policy names at least one
// of this provisioner's Editors or Viewers and no ServiceAccount of another install. A policy of another install
// fails with [execution.ErrForeign]; a missing policy, or one that names no principal of this install, gives
// [execution.LegacyNotProven]. In both cases nothing is deleted.
//
// The order is the one Substrate needs (lab proof, 2026-11-29): actors first, and only when no actor is left the
// tags, then the templates, then the atespace. DeleteAtespace answers "not empty" while any of them exists.
// Substrate lets a tag go while an actor still borrows its snapshot, and that actor then loses its home, so this
// call never deletes a tag in the same step as an actor or while an actor exists. One call does one step and
// answers [execution.LegacyInProgress] until the atespace is gone; a retry is always safe.
func (p *Provisioner) CleanupLegacyAtespace(ctx context.Context, name string) (execution.LegacyCleanup, string, error) {
	if !execution.IsLegacyWorkspaceName(name) {
		return "", "", fmt.Errorf("%w: %q is not a legacy workspace name", ErrName, name)
	}
	parent := &ateapiv1.ObjectRef{Name: name}
	if _, err := p.Control.GetAtespace(ctx, &ateapiv1.GetAtespaceRequest{Atespace: parent}); err != nil {
		if status.Code(err) == codes.NotFound {
			return execution.LegacyGone, "", nil
		}
		return "", "", fmt.Errorf("read atespace %s: %w", name, err)
	}
	pol, err := p.Control.GetAtespaceAccessPolicy(ctx, &ateapiv1.GetAtespaceAccessPolicyRequest{Atespace: parent, Name: PolicyName})
	switch {
	case status.Code(err) == codes.NotFound:
		return execution.LegacyNotProven, "the atespace has no access policy, so no install is proven to own it", nil
	case err != nil:
		return "", "", fmt.Errorf("read the access policy of atespace %s: %w", name, err)
	}
	if m := foreignMember(pol.GetBindings(), p.members()); m != "" {
		return "", "", fmt.Errorf("%w: the access policy of atespace %s names %s, a principal of another install", execution.ErrForeign, name, m)
	}
	if !namesAny(pol.GetBindings(), p.members()) {
		return execution.LegacyNotProven, "the access policy names no principal of this install", nil
	}

	// 1. Actors. A tag is not touched while any actor exists, even one that is being deleted.
	actors, err := p.listActors(ctx, name)
	if err != nil {
		return "", "", err
	}
	if len(actors) > 0 {
		for _, a := range actors {
			if a.GetStatus().GetState() == ateapiv1.ActorState_ACTOR_STATE_DELETING {
				continue
			}
			_, err := p.Control.DeleteActor(ctx, &ateapiv1.DeleteActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: name, Name: a.GetMetadata().GetName()}})
			if err != nil && status.Code(err) != codes.NotFound {
				return "", "", fmt.Errorf("delete actor %s/%s: %w", name, a.GetMetadata().GetName(), err)
			}
		}
		return execution.LegacyInProgress, fmt.Sprintf("%d actors are being deleted", len(actors)), nil
	}
	// 2. Tags, now that no actor borrows one.
	tags, err := p.listTags(ctx, name)
	if err != nil {
		return "", "", err
	}
	for _, t := range tags {
		_, err := p.Control.DeleteTag(ctx, &ateapiv1.DeleteTagRequest{Tag: &ateapiv1.ObjectRef{Atespace: name, Name: t}})
		if err != nil && status.Code(err) != codes.NotFound {
			return "", "", fmt.Errorf("delete tag %s/%s: %w", name, t, err)
		}
	}
	// 3. Templates.
	templates, err := p.listTemplates(ctx, name)
	if err != nil {
		return "", "", err
	}
	for _, t := range templates {
		_, err := p.Control.DeleteActorTemplate(ctx, &ateapiv1.DeleteActorTemplateRequest{ActorTemplate: &ateapiv1.ObjectRef{Atespace: name, Name: t}})
		if err != nil && status.Code(err) != codes.NotFound {
			return "", "", fmt.Errorf("delete template %s/%s: %w", name, t, err)
		}
	}
	// 4. The atespace. Its access policy goes with it.
	_, err = p.Control.DeleteAtespace(ctx, &ateapiv1.DeleteAtespaceRequest{Atespace: parent})
	switch status.Code(err) {
	case codes.OK:
		return execution.LegacyCleaned, "", nil
	case codes.NotFound:
		return execution.LegacyGone, "", nil
	case codes.FailedPrecondition:
		// Not empty: an object came while this call ran, or a delete is still in flight. The next call goes on.
		return execution.LegacyInProgress, "Substrate still holds objects in the atespace", nil
	}
	return "", "", fmt.Errorf("delete atespace %s: %w", name, err)
}

// namesAny reports whether the bindings name at least one of own.
func namesAny(bindings []*ateapiv1.Binding, own []string) bool {
	for _, b := range bindings {
		for _, m := range b.GetMembers() {
			if slices.Contains(own, m) {
				return true
			}
		}
	}
	return false
}

func (p *Provisioner) listActors(ctx context.Context, atespace string) ([]*ateapiv1.Actor, error) {
	var out []*ateapiv1.Actor
	token := ""
	for range listPages {
		resp, err := p.Control.ListActors(ctx, &ateapiv1.ListActorsRequest{Atespace: atespace, Options: &ateapiv1.ListOptions{PageToken: token}})
		if err != nil {
			return nil, fmt.Errorf("list the actors of atespace %s: %w", atespace, err)
		}
		for _, a := range resp.GetActors() {
			// A list with an empty atespace lists all of them: keep only this atespace's actors.
			if a.GetMetadata().GetAtespace() == atespace {
				out = append(out, a)
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("list the actors of atespace %s: more than %d pages", atespace, listPages)
}

func (p *Provisioner) listTags(ctx context.Context, atespace string) ([]string, error) {
	var out []string
	token := ""
	for range listPages {
		resp, err := p.Control.ListTags(ctx, &ateapiv1.ListTagsRequest{Atespace: atespace, Options: &ateapiv1.ListOptions{PageToken: token}})
		if err != nil {
			return nil, fmt.Errorf("list the tags of atespace %s: %w", atespace, err)
		}
		for _, t := range resp.GetTags() {
			if t.GetMetadata().GetAtespace() == atespace {
				out = append(out, t.GetMetadata().GetName())
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("list the tags of atespace %s: more than %d pages", atespace, listPages)
}

func (p *Provisioner) listTemplates(ctx context.Context, atespace string) ([]string, error) {
	var out []string
	token := ""
	for range listPages {
		resp, err := p.Control.ListActorTemplates(ctx, &ateapiv1.ListActorTemplatesRequest{Atespace: atespace, Options: &ateapiv1.ListOptions{PageToken: token}})
		if err != nil {
			return nil, fmt.Errorf("list the templates of atespace %s: %w", atespace, err)
		}
		for _, t := range resp.GetActorTemplates() {
			if t.GetMetadata().GetAtespace() == atespace {
				out = append(out, t.GetMetadata().GetName())
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return out, nil
		}
	}
	return nil, fmt.Errorf("list the templates of atespace %s: more than %d pages", atespace, listPages)
}
