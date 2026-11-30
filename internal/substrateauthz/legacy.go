// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// legacyName is the form of execution.WorkspaceName: "kw-" and 16 hex characters. Every atespace that a release
// before issue #1548 made has it, and no atespace of this install's form (execution.InstallWorkspaceName, with a
// dash after the owner part) matches it.
var legacyName = regexp.MustCompile("^" + regexp.QuoteMeta(execution.WorkspacePrefix) + "[0-9a-f]{16}$")

// CleanupStep is the stage of the clean-up of a legacy atespace that is still open after a call.
type CleanupStep string

// The stages, in the order the clean-up runs them (issue #1563, ADR 0128 amendment): actors first, then the tags
// that their snapshots made, then the templates, then the atespace itself.
const (
	StepActors    CleanupStep = "actors"
	StepTags      CleanupStep = "tags"
	StepTemplates CleanupStep = "templates"
	StepAtespace  CleanupStep = "atespace"
	// StepDone says that this call deleted the atespace.
	StepDone CleanupStep = "done"
	// StepAbsent says that the atespace was not there when the call started: it was never made, or an earlier
	// call deleted it. The call deleted nothing.
	StepAbsent CleanupStep = "absent"
)

// Valid reports whether s is one of the stages above.
func (s CleanupStep) Valid() bool {
	return slices.Contains([]CleanupStep{StepActors, StepTags, StepTemplates, StepAtespace, StepDone, StepAbsent}, s)
}

// Gone reports whether the atespace is gone after the call (StepDone or StepAbsent).
func (s CleanupStep) Gone() bool { return s == StepDone || s == StepAbsent }

const (
	// cleanupBatch bounds the objects that one call deletes, and the page of one list: a legacy atespace with
	// many objects takes more calls, never a longer one.
	cleanupBatch = 50
	// cleanupCallTimeout bounds each call to Substrate.
	cleanupCallTimeout = 20 * time.Second
)

// CleanLegacyAtespace is one bounded step of the removal of an atespace of the old form (kw-<16 hex>, issue
// #1563). It acts only when the access policy of the atespace proves that this install owns it: the members of the
// policy are exactly the ServiceAccounts of this install's reconciler and agentd (Editors and Viewers), and no
// other member, a person included. A policy that names a ServiceAccount of another install fails with
// [execution.ErrForeign]; a policy that is missing, that lacks one of ours, or that has a member that is no
// ServiceAccount fails with [execution.ErrUnproven]. Both fail before any delete, and both are for the caller to
// report and to leave alone.
//
// The order is fixed: all actors, then all tags, then all templates, then the atespace. A call works on the first
// stage that still has an object: it deletes up to cleanupBatch of them and returns that stage. The call that finds
// no object in a stage goes on to the next one in the same call. A tag is never deleted while an actor is left,
// also one that is still being deleted: Substrate v1.0.1 deletes a tag that an actor borrows, and the actor loses
// its home. A tag whose scope is not the atespace is left alone and fails the clean-up with [execution.ErrUnproven]:
// another atespace may borrow it. [StepDone] means that this call deleted the atespace, [StepAbsent] that it was
// not there when the call started. The call is idempotent.
//
// The caller must know that no reconciler can still create an actor in the atespace (the reconciler's fence,
// ADR 0128 amendment); the provisioner cannot know it, and does not check the database either.
func (p *Provisioner) CleanLegacyAtespace(ctx context.Context, name string) (CleanupStep, error) {
	if !legacyName.MatchString(name) {
		return "", fmt.Errorf("%w: %q is not an atespace of the old form", ErrName, name)
	}
	ref := &ateapiv1.ObjectRef{Name: name}
	if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.Atespace, error) {
		return p.Control.GetAtespace(c, &ateapiv1.GetAtespaceRequest{Atespace: ref})
	}); err != nil {
		if status.Code(err) == codes.NotFound {
			return StepAbsent, nil
		}
		return "", fmt.Errorf("read atespace %s: %w", name, err)
	}
	if err := p.proveLegacy(ctx, name); err != nil {
		return "", err
	}
	// Each stage lists the objects of the atespace. The listing is the check: a stage with no object is over.
	actors, err := p.cleanActors(ctx, name)
	if err != nil || actors {
		return StepActors, err
	}
	tags, err := p.cleanTags(ctx, name)
	if err != nil || tags {
		return StepTags, err
	}
	templates, err := p.cleanTemplates(ctx, name)
	if err != nil || templates {
		return StepTemplates, err
	}
	if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.Atespace, error) {
		return p.Control.DeleteAtespace(c, &ateapiv1.DeleteAtespaceRequest{Atespace: ref})
	}); err != nil {
		switch status.Code(err) {
		case codes.NotFound:
			// Another call deleted it after the read: this call did not.
			return StepAbsent, nil
		case codes.FailedPrecondition:
			// An object was made after the listings: the next call lists it. Substrate refuses the delete of an
			// atespace that is not empty, so nothing is lost.
			return StepAtespace, nil
		}
		return "", fmt.Errorf("delete atespace %s: %w", name, err)
	}
	return StepDone, nil
}

// bounded runs one call to Substrate with the per-call bound.
func bounded[T any](ctx context.Context, fn func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupCallTimeout)
	defer cancel()
	return fn(ctx)
}

// proveLegacy checks that the access policy of the atespace is this install's and no one else's.
func (p *Provisioner) proveLegacy(ctx context.Context, name string) error {
	own := slices.Compact(slices.Sorted(slices.Values(p.members())))
	if len(own) == 0 {
		return fmt.Errorf("%w: this provisioner knows no principal of its install", execution.ErrUnproven)
	}
	got, err := bounded(ctx, func(c context.Context) (*ateapiv1.AccessPolicy, error) {
		return p.Control.GetAtespaceAccessPolicy(c, &ateapiv1.GetAtespaceAccessPolicyRequest{Atespace: &ateapiv1.ObjectRef{Name: name}, Name: PolicyName})
	})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("%w: atespace %s has no access policy", execution.ErrUnproven, name)
	}
	if err != nil {
		return fmt.Errorf("read the access policy of atespace %s: %w", name, err)
	}
	bindings := got.GetBindings()
	if m := foreignMember(bindings, own); m != "" {
		return fmt.Errorf("%w: the access policy of atespace %s names %s, a principal of another install", execution.ErrForeign, name, m)
	}
	have := policyMembers(bindings)
	// Only a ServiceAccount proves an install. A person in the policy (also one that this provisioner was given as
	// an editor or a viewer) is no proof: the policy then is not the one that the provisioner of an install writes.
	for _, m := range have {
		if _, _, ok := ServiceAccountOf(m); !ok {
			return fmt.Errorf("%w: the access policy of atespace %s names %s, which is not a ServiceAccount", execution.ErrUnproven, name, m)
		}
	}
	if !slices.Equal(have, own) {
		return fmt.Errorf("%w: the access policy of atespace %s has the members %s, not exactly this install's (%s)",
			execution.ErrUnproven, name, strings.Join(have, ", "), strings.Join(own, ", "))
	}
	return nil
}

// policyMembers are the members of all bindings, sorted, each once.
func policyMembers(bindings []*ateapiv1.Binding) []string {
	var out []string
	for _, b := range bindings {
		out = append(out, b.GetMembers()...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// firstPage is the list option of one bounded page: the first, of cleanupBatch objects. A later call lists the
// rest, because the objects of this page are gone by then.
func firstPage() *ateapiv1.ListOptions { return &ateapiv1.ListOptions{PageSize: cleanupBatch} }

// cleanActors deletes up to cleanupBatch actors and reports whether any actor is left. An actor in the state
// deleting counts as left: it still holds its tag.
func (p *Provisioner) cleanActors(ctx context.Context, name string) (left bool, _ error) {
	got, err := bounded(ctx, func(c context.Context) (*ateapiv1.ListActorsResponse, error) {
		return p.Control.ListActors(c, &ateapiv1.ListActorsRequest{Atespace: name, Options: firstPage()})
	})
	if err != nil {
		return false, fmt.Errorf("list the actors of atespace %s: %w", name, err)
	}
	actors := got.GetActors()
	for _, a := range actors {
		if a.GetStatus().GetState() == ateapiv1.ActorState_ACTOR_STATE_DELETING {
			continue
		}
		if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.Actor, error) {
			return p.Control.DeleteActor(c, &ateapiv1.DeleteActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: name, Name: a.GetMetadata().GetName()}})
		}); err != nil && status.Code(err) != codes.NotFound {
			return true, fmt.Errorf("delete actor %s of atespace %s: %w", a.GetMetadata().GetName(), name, err)
		}
	}
	return len(actors) > 0, nil
}

// cleanTags deletes up to cleanupBatch tags and reports whether any tag was listed. The caller has seen no actor.
func (p *Provisioner) cleanTags(ctx context.Context, name string) (left bool, _ error) {
	got, err := bounded(ctx, func(c context.Context) (*ateapiv1.ListTagsResponse, error) {
		return p.Control.ListTags(c, &ateapiv1.ListTagsRequest{Atespace: name, Options: firstPage()})
	})
	if err != nil {
		return false, fmt.Errorf("list the tags of atespace %s: %w", name, err)
	}
	tags := got.GetTags()
	for _, t := range tags {
		if t.GetScope() != ateapiv1.TagScope_TAG_SCOPE_ATESPACE {
			return true, fmt.Errorf("%w: tag %s of atespace %s is not scoped to the atespace and may be borrowed from outside",
				execution.ErrUnproven, t.GetMetadata().GetName(), name)
		}
	}
	for _, t := range tags {
		if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.Tag, error) {
			return p.Control.DeleteTag(c, &ateapiv1.DeleteTagRequest{Tag: &ateapiv1.ObjectRef{Atespace: name, Name: t.GetMetadata().GetName()}})
		}); err != nil && status.Code(err) != codes.NotFound {
			return true, fmt.Errorf("delete tag %s of atespace %s: %w", t.GetMetadata().GetName(), name, err)
		}
	}
	return len(tags) > 0, nil
}

// cleanTemplates deletes up to cleanupBatch templates and reports whether any template was listed.
func (p *Provisioner) cleanTemplates(ctx context.Context, name string) (left bool, _ error) {
	got, err := bounded(ctx, func(c context.Context) (*ateapiv1.ListActorTemplatesResponse, error) {
		return p.Control.ListActorTemplates(c, &ateapiv1.ListActorTemplatesRequest{Atespace: name, Options: firstPage()})
	})
	if err != nil {
		return false, fmt.Errorf("list the templates of atespace %s: %w", name, err)
	}
	templates := got.GetActorTemplates()
	for _, t := range templates {
		if _, err := bounded(ctx, func(c context.Context) (*ateapiv1.ActorTemplate, error) {
			return p.Control.DeleteActorTemplate(c, &ateapiv1.DeleteActorTemplateRequest{ActorTemplate: &ateapiv1.ObjectRef{Atespace: name, Name: t.GetMetadata().GetName()}})
		}); err != nil && status.Code(err) != codes.NotFound {
			return true, fmt.Errorf("delete template %s of atespace %s: %w", t.GetMetadata().GetName(), name, err)
		}
	}
	return len(templates) > 0, nil
}
