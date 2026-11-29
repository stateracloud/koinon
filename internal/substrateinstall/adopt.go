// SPDX-License-Identifier: Apache-2.0

package substrateinstall

import (
	"context"
	"fmt"
	"strings"

	"github.com/stateracloud/koinon/internal/execution"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// AdoptAtespaces is the explicit takeover of the atespaces of one install (issue #1548, ADR 0128 amendment). The
// provisioner never writes over an access policy that names another install's ServiceAccounts, so a restored
// install whose live install is gone cannot reach the atespaces that the live install made. An operator who
// decided the takeover runs this: it lists the atespaces whose name carries the owner ID of the mark (the restored
// install must hold the mark of the install it replaces: ADR 0106 says how to put the old mark Secret back), and
// writes this install's policy (editors and viewers) over each. It acts as the installer's global owner, so a
// compromised reconciler cannot ask for it. It returns the names it wrote; a policy that is this install's
// already is left alone.
func (i *Installer) AdoptAtespaces(ctx context.Context, mark string, editors, viewers []string) ([]string, error) {
	if mark == "" {
		return nil, fmt.Errorf("adopt: the install mark is empty")
	}
	prefix := execution.WorkspaceOwnerPrefix(execution.OwnerID(mark))
	dial := i.Control
	if dial == nil {
		dial = i.openControl
	}
	ctl, closeFn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	prov := &substrateauthz.Provisioner{Control: ctl, Editors: editors, Viewers: viewers}
	var done []string
	token := ""
	for {
		page, err := ctl.ListAtespaces(ctx, &ateapiv1.ListAtespacesRequest{Options: &ateapiv1.ListOptions{PageToken: token}})
		if err != nil {
			return done, fmt.Errorf("list the atespaces: %w", err)
		}
		for _, as := range page.GetAtespaces() {
			name := as.GetMetadata().GetName()
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			if err := prov.AdoptAtespace(ctx, name); err != nil {
				return done, fmt.Errorf("adopt atespace %s: %w", name, err)
			}
			done = append(done, name)
			_, _ = fmt.Fprintf(i.Out, "adopted atespace %s\n", name)
		}
		if token = page.GetNextPageToken(); token == "" {
			return done, nil
		}
	}
}
