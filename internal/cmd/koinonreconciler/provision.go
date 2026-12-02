// SPDX-License-Identifier: Apache-2.0

package koinonreconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/substrateauthz"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

// provisionConfig is the setting of "koinon-reconciler provision" (ADR 0128).
type provisionConfig struct {
	listen, kubeconfig, audience                  string
	controlAddress, caFile, serverName, tokenFile string
	installMark                                   string
	callers, editors, viewers                     []string
}

// newProvisionCommand is the provisioner: the one Koinon component with the global owner role in Substrate. It
// has no database, no gateway and no key; it only creates org atespaces for the reconciler.
func newProvisionCommand() *cobra.Command {
	var c provisionConfig
	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Create the Substrate atespace of an org and write its access policy for the reconciler (ADR 0128)",
		Args:  cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.ValidateRequiredFlags(); err != nil {
				return err
			}
			if err := c.validateInstallMark(); err != nil {
				return err
			}
			return c.validateMembers()
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return provision(cmd.Context(), c) },
	}
	fs := cmd.Flags()
	fs.StringVar(&c.listen, "listen", ":8086", "address of the HTTP interface (POST /v1/atespaces, POST /v1/legacy-atespaces, GET /healthz)")
	fs.StringVar(&c.kubeconfig, "kubeconfig", "", "kubeconfig for the TokenReview client; empty uses the pod's ServiceAccount")
	fs.StringVar(&c.audience, "token-audience", "koinon-provisioner", "audience of the ServiceAccount tokens that callers send")
	fs.StringVar(&c.controlAddress, "substrate-control-address", "", "Agent Substrate's control API (ateapi) host:port")
	fs.StringVar(&c.caFile, "substrate-ca-file", "", "CA file that signed ateapi's certificate (the chart mounts the servicedns signer's ClusterTrustBundle); read again when it changes; empty uses the system roots")
	fs.StringVar(&c.serverName, "substrate-server-name", "", "name checked against ateapi's certificate")
	fs.StringVar(&c.tokenFile, "substrate-token-file", "", "projected ServiceAccount token (ateapi audience) of the provisioner")
	fs.StringSliceVar(&c.callers, "caller", nil, "username (system:serviceaccount:<ns>:<name>) that may ask; the reconciler")
	fs.StringSliceVar(&c.editors, "editor", nil, "policy member (user:system:serviceaccount:<ns>:<name>) that gets editor in each org atespace")
	fs.StringSliceVar(&c.viewers, "viewer", nil, "policy member that gets viewer in each org atespace")
	fs.StringVar(&c.installMark, "install-mark", "", "this install's random mark (the chart's koinon-install-mark Secret, KOINON_INSTALL_MARK); the provisioner takes only atespace names that carry this install's owner")
	for _, n := range []string{"substrate-control-address", "substrate-token-file", "caller", "editor", "install-mark"} {
		if err := cmd.MarkFlagRequired(n); err != nil {
			panic(fmt.Sprintf("%s: %v", cmd.Name(), err))
		}
	}
	return cmd
}

// validateInstallMark refuses an empty --install-mark (KOINON_INSTALL_MARK=""). A required flag accepts an empty
// value, and OwnerID("") is a hash like any other, so the provisioner would start and take every atespace name that
// carries it (issue #1564). The chart always sets a mark; an install outside the chart must too.
func (c provisionConfig) validateInstallMark() error {
	if strings.TrimSpace(c.installMark) == "" {
		return errors.New("--install-mark must not be empty: its hash is part of every atespace name that this provisioner takes (KOINON_INSTALL_MARK)")
	}
	return nil
}

// validateMembers refuses an --editor or a --viewer that is not the policy member of a ServiceAccount. The members are
// the reconciler and agentd of this install; a person in their place would be written into every org atespace, and
// the clean-up of a legacy atespace takes only ServiceAccounts as the proof of an install (issue #1563).
func (c provisionConfig) validateMembers() error {
	for _, f := range []struct {
		flag    string
		members []string
	}{{"editor", c.editors}, {"viewer", c.viewers}} {
		for _, m := range f.members {
			if _, _, ok := substrateauthz.ServiceAccountOf(m); !ok {
				return fmt.Errorf("--%s %q is not a ServiceAccount member (user:system:serviceaccount:<ns>:<name>)", f.flag, m)
			}
		}
	}
	return nil
}

func provision(ctx context.Context, c provisionConfig) error {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	kube, err := kubeClient(c.kubeconfig)
	if err != nil {
		return err
	}
	ctl, closer, err := substrate.DialControl(substrate.Endpoint{
		ControlAddr: c.controlAddress, CAFile: c.caFile, ServerName: c.serverName, BearerTokenFile: c.tokenFile,
	})
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	prov := &substrateauthz.Provisioner{Control: ctl, Editors: c.editors, Viewers: c.viewers, Owner: execution.OwnerID(c.installMark)}
	srv := &substrateauthz.Server{
		Ensurer: prov,
		Cleaner: prov,
		Auth:    tokenreview.Reviewer{Kube: kube, Audience: c.audience},
		Callers: c.callers,
		Log:     log,
	}
	hs := &http.Server{Addr: c.listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("koinon-reconciler provision: serving", "addr", c.listen, "callers", c.callers)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
