// SPDX-License-Identifier: Apache-2.0

package substrateinstall

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// ErrAdoptNotConfirmed is the error of an adopt that printed what it would replace and wrote nothing, because the
// operator did not confirm it (Adopt.Yes).
var ErrAdoptNotConfirmed = errors.New("adopt: nothing written; check the members above and run again with --yes")

// Adopt is one takeover of the atespaces of the install that this install replaces.
type Adopt struct {
	// Mark is the install mark that both installs hold (the restored install put the old mark Secret back).
	Mark string
	// Editors and Viewers are this install's policy members: its reconciler and its agentd.
	Editors, Viewers []string
	// Replaces are the policy members of the reconciler and agentd of the install this install replaces. A policy
	// whose ServiceAccount members are not exactly these is refused, and then nothing is written.
	Replaces []string
	// Yes confirms the takeover. Without it, adopt prints the members it would replace and writes nothing.
	Yes bool
}

// AdoptReleases is the Adopt by the Helm release to, in namespace, of the atespaces of the release from, in
// fromNamespace: the members are the reconciler and agentd ServiceAccounts that the chart names for each release
// (its release name, nameOverride and fullnameOverride). The caller sets Mark and Yes.
func AdoptReleases(namespace string, to substrateauthz.ChartNames, fromNamespace string, from substrateauthz.ChartNames) Adopt {
	return Adopt{
		Editors: []string{substrateauthz.Member(namespace, to.Component("reconciler"))},
		Viewers: []string{substrateauthz.Member(namespace, to.Component("agentd"))},
		Replaces: []string{
			substrateauthz.Member(fromNamespace, from.Component("reconciler")),
			substrateauthz.Member(fromNamespace, from.Component("agentd")),
		},
	}
}

// AdoptAtespaces is the explicit takeover of the atespaces of one install (issue #1548, ADR 0128 amendment). The
// provisioner never writes over an access policy that names another install's ServiceAccounts, so a restored
// install whose live install is gone cannot reach the atespaces that the live install made. An operator who
// decided the takeover runs this: it lists the atespaces whose name carries the owner ID of the mark (the restored
// install must hold the mark of the install it replaces: ADR 0106 says how to put the old mark Secret back).
//
// It first reads every policy and prints, for each atespace, the members it will replace. It refuses the whole
// takeover, with no write, when a policy names a ServiceAccount set that is neither this install's nor exactly
// a.Replaces (a third install, or a release the operator did not name). Without a.Yes it stops there with
// [ErrAdoptNotConfirmed]. With it, it writes this install's policy (editors and viewers) over each; the provisioner
// checks each policy again in the write. It acts as the installer's global owner, so a compromised reconciler cannot
// ask for it. It returns the names it wrote; a policy that is this install's already is left alone.
func (i *Installer) AdoptAtespaces(ctx context.Context, a Adopt) ([]string, error) {
	if a.Mark == "" {
		return nil, fmt.Errorf("adopt: the install mark is empty")
	}
	if len(a.Replaces) == 0 {
		return nil, fmt.Errorf("adopt: name the install it replaces (its namespace and release)")
	}
	if err := i.adoptServiceAccountsExist(ctx, slices.Concat(a.Editors, a.Viewers)); err != nil {
		return nil, err
	}
	prefix := execution.WorkspaceOwnerPrefix(execution.OwnerID(a.Mark))
	dial := i.Control
	if dial == nil {
		dial = i.openControl
	}
	ctl, closeFn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	prov := &substrateauthz.Provisioner{Control: ctl, Editors: a.Editors, Viewers: a.Viewers}

	var names []string
	token := ""
	for {
		page, err := ctl.ListAtespaces(ctx, &ateapiv1.ListAtespacesRequest{Options: &ateapiv1.ListOptions{PageToken: token}})
		if err != nil {
			return nil, fmt.Errorf("list the atespaces: %w", err)
		}
		for _, as := range page.GetAtespaces() {
			if name := as.GetMetadata().GetName(); strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		if token = page.GetNextPageToken(); token == "" {
			break
		}
	}

	ours := strings.Join(append(append([]string(nil), a.Editors...), a.Viewers...), ", ")
	var refused []error
	for _, name := range names {
		change, err := prov.AdoptPlan(ctx, name, a.Replaces)
		switch {
		case err != nil:
			refused = append(refused, err)
			_, _ = fmt.Fprintf(i.Out, "refuse atespace %s: %v\n", name, err)
		case change.NoPolicy:
			_, _ = fmt.Fprintf(i.Out, "atespace %s: no access policy; create one with %s\n", name, ours)
		case change.Repair:
			_, _ = fmt.Fprintf(i.Out, "atespace %s: repair the policy to %s\n", name, ours)
		case change.None():
			_, _ = fmt.Fprintf(i.Out, "atespace %s: the policy is this install's already\n", name)
		default:
			_, _ = fmt.Fprintf(i.Out, "atespace %s: replace %s with %s\n", name, strings.Join(change.Replace, ", "), ours)
		}
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("adopt: nothing written: %w", errors.Join(refused...))
	}
	if !a.Yes {
		return nil, ErrAdoptNotConfirmed
	}
	var done []string
	for _, name := range names {
		if err := prov.AdoptAtespace(ctx, name, a.Replaces); err != nil {
			return done, fmt.Errorf("adopt atespace %s: %w", name, err)
		}
		done = append(done, name)
		_, _ = fmt.Fprintf(i.Out, "adopted atespace %s\n", name)
	}
	return done, nil
}

// adoptServiceAccountsExist checks, before any call to Substrate, that each member (see [substrateauthz.Member]) is
// a ServiceAccount that exists in its namespace. A name that the chart did not give (a renamed release, a
// fullnameOverride the operator did not pass) would get the atespaces, and the pods of this install could not use
// them, so adopt refuses it.
func (i *Installer) adoptServiceAccountsExist(ctx context.Context, members []string) error {
	if len(members) == 0 {
		return fmt.Errorf("adopt: no member of this install to write")
	}
	for _, m := range members {
		ns, name, ok := substrateauthz.ServiceAccountOf(m)
		if !ok {
			return fmt.Errorf("adopt: %q is not the member of a ServiceAccount", m)
		}
		if _, err := i.Kube.CoreV1().ServiceAccounts(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("adopt: nothing written: this install has no ServiceAccount %s/%s; check --koinon-namespace, --koinon-release, --koinon-name-override and --koinon-fullname-override", ns, name)
			}
			return fmt.Errorf("adopt: read the ServiceAccount %s/%s: %w", ns, name, err)
		}
	}
	return nil
}
