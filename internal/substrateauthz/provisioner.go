// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
)

// ErrName is returned for an atespace name that is not a Koinon workspace name.
var ErrName = errors.New("not a Koinon workspace name")

// ErrOwner is returned by [Provisioner.EnsureAtespace] for a workspace name that does not carry this install's
// owner prefix ([execution.WorkspaceOwnerPrefix]): the atespace is another install's, or no install's, so this
// provisioner neither creates it nor writes its policy (issue #1548).
var ErrOwner = errors.New("the atespace name does not carry this install's owner")

// workspaceName is the form of execution.InstallWorkspaceName: "kw-", 8 hex characters of the install's owner ID, "-",
// 16 hex characters (issue #1548). A name without the owner part is not accepted: it would belong to no install.
var workspaceName = regexp.MustCompile("^" + regexp.QuoteMeta(execution.WorkspacePrefix) + "[0-9a-f]{8}-[0-9a-f]{16}$")

// Provisioner creates org atespaces and owns their access policy. Its principal holds the global owner role in
// Substrate, so it is the only Koinon component that does (ADR 0128). It takes no input but a workspace name of
// the form execution.InstallWorkspaceName gives for its own Owner, so the caller cannot make it touch any other
// atespace. It never takes
// over an atespace whose access policy names a ServiceAccount of another install: it refuses with
// [execution.ErrForeign] (issue #1548, ADR 0128 amendment). [Provisioner.AdoptAtespace] is the one way to take it over.
type Provisioner struct {
	Control ateapiv1.ControlClient
	// Editors and Viewers are the policy members (see [Member]) that get editor and viewer in every org atespace:
	// the reconciler and agentd.
	Editors, Viewers []string
	// Owner is this install's [execution.OwnerID] (the hash of its install mark). EnsureAtespace takes only a name
	// that starts with [execution.WorkspaceOwnerPrefix] of it; with no Owner it takes none.
	Owner string
}

// EnsureAtespace creates the atespace when it is missing and writes its access policy when that is missing or
// differs. It owns the policy of an atespace that is its install's, so a full replacement is safe and it repairs
// drift. It never writes over a policy that names a ServiceAccount that is not one of its own Editors or Viewers:
// that atespace belongs to another install (a restored copy that holds the same install mark, a release that was
// renamed), and the call fails with [execution.ErrForeign] before any write. It is idempotent, so a retry after
// any failure, a second caller and an atespace that exists from before the provisioner are all fine. A name
// without this install's owner prefix fails with [ErrOwner] before any call to Substrate.
func (p *Provisioner) EnsureAtespace(ctx context.Context, name string) error {
	if !workspaceName.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrName, name)
	}
	if !execution.OwnsWorkspace(p.Owner, name) {
		return fmt.Errorf("%w: %q", ErrOwner, name)
	}
	return p.ensure(ctx, name, nil)
}

// AdoptAtespace makes an atespace that exists this install's: it writes the policy over the policy of the install
// it replaces. It is the explicit takeover step of a restore after the live install is gone (issue #1548); the
// installer runs it as an operator command, and the HTTP interface does not offer it. The atespace must exist.
// replaces are the policy members (see [Member]) of the replaced install's reconciler and agentd. It overwrites only a
// policy whose ServiceAccount members are exactly those: a policy that names any other ServiceAccount (a third
// install, a renamed release) fails with [execution.ErrForeign] before any write. A policy that is this install's
// already is repaired as by EnsureAtespace.
func (p *Provisioner) AdoptAtespace(ctx context.Context, name string, replaces []string) error {
	if len(replaces) == 0 {
		return fmt.Errorf("adopt atespace %s: name the members of the install it replaces", name)
	}
	return p.ensure(ctx, name, replaces)
}

// AdoptChange is what [Provisioner.AdoptPlan] finds for one atespace.
type AdoptChange struct {
	// NoPolicy says the atespace has no access policy: the takeover creates this install's.
	NoPolicy bool
	// Repair says the policy names no ServiceAccount of another install but differs from this install's (a person
	// in it, or one of this install's members missing): the takeover writes this install's policy over it, as
	// EnsureAtespace does.
	Repair bool
	// Replace are the ServiceAccount members of the policy that the takeover replaces. It is empty when the policy
	// names no ServiceAccount of another install, or when there is none (NoPolicy).
	Replace []string
}

// None says the takeover changes nothing: the policy is this install's already.
func (c AdoptChange) None() bool { return !c.NoPolicy && !c.Repair && len(c.Replace) == 0 }

// AdoptPlan is what AdoptAtespace would do to the atespace name, with no write (see [AdoptChange]): it compares
// the full bindings with this install's, so a policy that AdoptAtespace repairs is reported as a repair. Or it is
// [execution.ErrForeign] when the policy names a ServiceAccount that is neither this install's nor exactly the
// replaced install's.
func (p *Provisioner) AdoptPlan(ctx context.Context, name string, replaces []string) (AdoptChange, error) {
	cur, err := p.Control.GetAtespaceAccessPolicy(ctx, &ateapiv1.GetAtespaceAccessPolicyRequest{Atespace: &ateapiv1.ObjectRef{Name: name}, Name: PolicyName})
	if status.Code(err) == codes.NotFound {
		return AdoptChange{NoPolicy: true}, nil
	}
	if err != nil {
		return AdoptChange{}, fmt.Errorf("read the access policy of atespace %s: %w", name, err)
	}
	if foreignMember(cur.GetBindings(), p.members()) == "" {
		// The full bindings, not only the ServiceAccounts: ensure writes the policy whenever they differ.
		return AdoptChange{Repair: !sameBindings(cur.GetBindings(), p.bindings())}, nil
	}
	if err := adoptable(name, cur.GetBindings(), replaces); err != nil {
		return AdoptChange{}, err
	}
	return AdoptChange{Replace: serviceAccounts(cur.GetBindings())}, nil
}

// adoptable checks that the ServiceAccount members of bindings are exactly replaces.
func adoptable(name string, bindings []*ateapiv1.Binding, replaces []string) error {
	have := serviceAccounts(bindings)
	want := slices.Clone(replaces)
	slices.Sort(want)
	want = slices.Compact(want)
	if !slices.Equal(have, want) {
		return fmt.Errorf("%w: the access policy of atespace %s names %s, not exactly the members of the install it replaces (%s)",
			execution.ErrForeign, name, strings.Join(have, ", "), strings.Join(want, ", "))
	}
	return nil
}

// serviceAccounts are the ServiceAccount members of bindings, sorted, each once.
func serviceAccounts(bindings []*ateapiv1.Binding) []string {
	var out []string
	for _, b := range bindings {
		for _, m := range b.GetMembers() {
			if strings.HasPrefix(m, serviceAccountPrefix) {
				out = append(out, m)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ensure is EnsureAtespace with replaces nil, and AdoptAtespace with replaces set.
func (p *Provisioner) ensure(ctx context.Context, name string, replaces []string) error {
	adopt := replaces != nil
	if !workspaceName.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrName, name)
	}
	if !adopt {
		_, err := p.Control.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{
			Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name}},
		})
		if err != nil && status.Code(err) != codes.AlreadyExists {
			return fmt.Errorf("create atespace %s: %w", name, err)
		}
	}
	want := p.bindings()
	parent := &ateapiv1.ObjectRef{Name: name}
	var last error
	for range retries {
		cur, err := p.Control.GetAtespaceAccessPolicy(ctx, &ateapiv1.GetAtespaceAccessPolicyRequest{Atespace: parent, Name: PolicyName})
		switch {
		case status.Code(err) == codes.NotFound:
			_, err = p.Control.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
				Atespace:     parent,
				AccessPolicy: &ateapiv1.AccessPolicy{Metadata: &ateapiv1.ResourceMetadata{Name: PolicyName}, Bindings: want},
			})
		case err != nil:
		case !adopt && foreignMember(cur.GetBindings(), p.members()) != "":
			return fmt.Errorf("%w: the access policy of atespace %s names %s, a principal of another install", execution.ErrForeign, name, foreignMember(cur.GetBindings(), p.members()))
		case adopt && foreignMember(cur.GetBindings(), p.members()) != "":
			// The check runs on the policy this write replaces (its version guards the update), so a policy that
			// changed after the operator's look is checked again.
			if aerr := adoptable(name, cur.GetBindings(), replaces); aerr != nil {
				return aerr
			}
			_, err = p.Control.UpdateAtespaceAccessPolicy(ctx, &ateapiv1.UpdateAtespaceAccessPolicyRequest{
				Atespace: parent,
				AccessPolicy: &ateapiv1.AccessPolicy{
					Metadata: &ateapiv1.ResourceMetadata{Name: PolicyName, Uid: cur.GetMetadata().GetUid(), Version: cur.GetMetadata().GetVersion()},
					Bindings: want,
				},
			})
		case sameBindings(cur.GetBindings(), want):
			return nil
		default:
			_, err = p.Control.UpdateAtespaceAccessPolicy(ctx, &ateapiv1.UpdateAtespaceAccessPolicyRequest{
				Atespace: parent,
				AccessPolicy: &ateapiv1.AccessPolicy{
					Metadata: &ateapiv1.ResourceMetadata{Name: PolicyName, Uid: cur.GetMetadata().GetUid(), Version: cur.GetMetadata().GetVersion()},
					Bindings: want,
				},
			})
		}
		if err == nil {
			return nil
		}
		if !conflict(err) {
			return fmt.Errorf("write the access policy of atespace %s: %w", name, err)
		}
		last = err
	}
	return fmt.Errorf("the access policy of atespace %s kept changing: %w", name, last)
}

// bindings is the access policy of an atespace of this install: Editors as editor, Viewers as viewer.
func (p *Provisioner) bindings() []*ateapiv1.Binding {
	return Bindings(map[string][]string{RoleEditor: p.Editors, RoleViewer: p.Viewers})
}

// members is every principal this provisioner's install puts in a policy.
func (p *Provisioner) members() []string {
	return slices.Concat(p.Editors, p.Viewers)
}

// serviceAccountPrefix starts the policy member of every Kubernetes ServiceAccount (see [Member]).
const serviceAccountPrefix = "user:system:serviceaccount:"

// foreignMember returns the first member of the bindings that is a ServiceAccount and not one of own, or "". A
// ServiceAccount is how every install's reconciler and agentd are named, so one that is not ours is another
// install's. A member that is no ServiceAccount (a person) is not an owner of the atespace and is replaced as
// before.
func foreignMember(bindings []*ateapiv1.Binding, own []string) string {
	for _, b := range bindings {
		for _, m := range b.GetMembers() {
			if strings.HasPrefix(m, serviceAccountPrefix) && !slices.Contains(own, m) {
				return m
			}
		}
	}
	return ""
}
