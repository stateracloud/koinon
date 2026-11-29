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

// workspaceName is the form of execution.InstallWorkspaceName: "kw-", 8 hex characters of the install's owner ID, "-",
// 16 hex characters (issue #1548). A name without the owner part is not accepted: it would belong to no install.
var workspaceName = regexp.MustCompile("^" + regexp.QuoteMeta(execution.WorkspacePrefix) + "[0-9a-f]{8}-[0-9a-f]{16}$")

// Provisioner creates org atespaces and owns their access policy. Its principal holds the global owner role in
// Substrate, so it is the only Koinon component that does (ADR 0128). It takes no input but a workspace name of
// the form execution.InstallWorkspaceName gives, so the caller cannot make it touch any other atespace. It never takes
// over an atespace whose access policy names a ServiceAccount of another install: it refuses with
// [execution.ErrForeign] (issue #1548, ADR 0128 amendment). [Provisioner.AdoptAtespace] is the one way to take it over.
type Provisioner struct {
	Control ateapiv1.ControlClient
	// Editors and Viewers are the policy members (see [Member]) that get editor and viewer in every org atespace:
	// the reconciler and agentd.
	Editors, Viewers []string
}

// EnsureAtespace creates the atespace when it is missing and writes its access policy when that is missing or
// differs. It owns the policy of an atespace that is its install's, so a full replacement is safe and it repairs
// drift. It never writes over a policy that names a ServiceAccount that is not one of its own Editors or Viewers:
// that atespace belongs to another install (a restored copy that holds the same install mark, a release that was
// renamed), and the call fails with [execution.ErrForeign] before any write. It is idempotent, so a retry after
// any failure, a second caller and an atespace that exists from before the provisioner are all fine.
func (p *Provisioner) EnsureAtespace(ctx context.Context, name string) error {
	return p.ensure(ctx, name, false)
}

// AdoptAtespace makes an atespace that exists this install's: it writes the policy over a policy of another
// install. It is the explicit takeover step of a restore after the live install is gone (issue #1548); the
// installer runs it as an operator command, and the HTTP interface does not offer it. The atespace must exist.
func (p *Provisioner) AdoptAtespace(ctx context.Context, name string) error {
	return p.ensure(ctx, name, true)
}

func (p *Provisioner) ensure(ctx context.Context, name string, adopt bool) error {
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
	want := Bindings(map[string][]string{RoleEditor: p.Editors, RoleViewer: p.Viewers})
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
