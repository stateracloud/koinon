// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/stateracloud/koinon/internal/preflight"

	"github.com/stateracloud/koinon/internal/substrateauthz"
	"github.com/stateracloud/koinon/internal/substrateinstall"
)

// execRunner runs git, go and the ate-setup that the installer built. Its env is added to the
// environment of every child: the installer sets KUBECONFIG there for ate-setup, so no child reads the
// operator's ambient kubeconfig.
type execRunner struct{ env []string }

func (r execRunner) command(ctx context.Context, dir, name string, args, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // name is git, go or the binary the installer built
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), r.env...), env...)
	return cmd
}

func (r execRunner) Run(ctx context.Context, dir, name string, args, env []string, out io.Writer) error {
	cmd := r.command(ctx, dir, name, args, env)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func (r execRunner) Output(ctx context.Context, dir, name string, args []string) (string, error) {
	out, err := r.command(ctx, dir, name, args, nil).Output()
	return string(out), err
}

// newSubstrateCommand is "koinon-api substrate": the Substrate installer step (ADR 0119 D4).
func newSubstrateCommand() *cobra.Command {
	var (
		c       preflightConfig
		profile substrateinstall.Profile
		source  string
		// koinonNamespace, koinonRelease and apiTokenFile name the provisioner's ServiceAccount and the token of the
		// grant (ADR 0128).
		koinonNamespace, apiTokenFile, apiCAFile string
		// koinon names the release's objects (its name and the chart's name overrides).
		koinon substrateauthz.ChartNames
		// platform is the value of --platform; kind is the deprecated --kind.
		platform string
		kind     bool
		// removeRouterIDs is --remove-router-id.
		removeRouterIDs []string
		// egressCallout and egressCalloutPort are --egress-callout and --egress-callout-port (ADR 0139).
		egressCallout     string
		egressCalloutPort int
		clusterDomain     string
	)
	cmd := &cobra.Command{Use: "substrate", Short: "Install Agent Substrate, Koinon's execution layer (ADR 0119)"}
	install := &cobra.Command{
		Use:   "install",
		Short: "Build the pinned ate-setup, check the prerequisites, run it with the Koinon profile, then run the preflight",
		Long: "Exports the pinned Substrate commit from a git repository, builds ate-setup from that export, then runs the Substrate prerequisite preflight (Kubernetes 1.37 or later, the node devices of the vm tier, a " +
			"service-account issuer that Substrate's api server can validate from a pod) and stops before it installs anything when one fails. " +
			"Then it runs ate-setup deploy ate-system (" + substrateinstall.PinnedVersion + ", pre-built images) with the Koinon profile, waits for the CRDs, " +
			"lets the router accept the atenet client and runs the full preflight. Run it before helm install " +
			"with execution.driver: substrate.",
		Args: cobra.NoArgs,
		PreRunE: func(*cobra.Command, []string) error {
			// The release namespace may not exist before helm install and the installer creates nothing
			// there, so the NetworkPolicy probe (a pod pair in that namespace) is left to the chart's preflight.
			c.netpolProbe = false
			if c.kubeconfig == "" || c.kubeContext == "" {
				return errors.New("substrate install needs --kubeconfig and --context: it does not act on the ambient current context")
			}
			if !c.substrateProbes {
				return errors.New("substrate install runs the probe pods: --substrate-probes=false is only for preflight")
			}
			if !c.substrateGVisor {
				return errors.New("substrate install sets the gVisor check from --sandbox-classes: --substrate-gvisor=false is only for preflight")
			}
			if c.substrateIssuer != "" {
				// The install writes the issuer ate-setup trusts; a second flag for the probe alone could disagree with it.
				return errors.New("substrate install takes the issuer from --expected-jwt-issuer: --substrate-expected-issuer is only for preflight")
			}
			if kind {
				if platform != "" && platform != string(substrateinstall.PlatformKind) {
					return errors.New("--kind means --platform kind and conflicts with --platform " + platform)
				}
				platform = string(substrateinstall.PlatformKind)
			}
			p, err := substrateinstall.ParsePlatform(platform)
			if err != nil {
				return err
			}
			profile.Platform = p
			// The router allow-list gets agentd's identity, the only Koinon pod with one (issue #1446).
			if c.substrateAgentdSA == "" {
				c.substrateAgentdNS = koinonNamespace
				c.substrateAgentdSA = koinon.Component("agentd")
			}
			// The egress callout (ADR 0139 slice 1): the chart's gateway.egressCallout Service of this release.
			callout, err := substrateinstall.ParseEgressCallout(egressCallout)
			if err != nil {
				return err
			}
			if callout {
				profile.EgressCallout = substrateinstall.EgressCallout{
					Namespace: koinonNamespace, Service: koinon.Component("gateway-callout"), Port: egressCalloutPort, ClusterDomain: clusterDomain,
				}
			}
			return c.validate()
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			checker, kube, closeGateway, err := buildChecker(c)
			if err != nil {
				return err
			}
			defer closeGateway()
			return (&substrateinstall.Installer{
				Kube: kube, Dynamic: checker.Dynamic, Checker: checker, Runner: execRunner{env: []string{"KUBECONFIG=" + c.kubeconfig}},
				SourceRepo: source, Kubeconfig: c.kubeconfig, Context: c.kubeContext, Profile: profile, Out: cmd.OutOrStdout(),
				ProvisionerNamespace: koinonNamespace, ProvisionerServiceAccount: koinon.Component("provisioner"),
				APITokenFile:    apiTokenFile,
				APICAFile:       apiCAFile,
				RemoveRouterIDs: removeRouterIDs,
			}).Install(cmd.Context())
		},
	}
	c.flags(install.Flags())
	f := install.Flags()
	f.StringVar(&source, "substrate-source", "", "git repository (a clone of Substrate) that holds the pinned commit "+substrateinstall.PinnedCommit+" ("+substrateinstall.PinnedVersion+"); the installer exports it and builds ate-setup from the export")
	f.StringArrayVar(&removeRouterIDs, "remove-router-id", nil, "SPIFFE ID to drop from the router allow-list (repeatable). The installer keeps every identity that the live router allows, so a stale one from an uninstalled install leaves only by this flag. The atenet client and this install's agentd ID cannot be removed")
	f.StringVar(&profile.StorageBucket, "storage-bucket", "", "object-storage bucket for snapshots")
	f.StringVar(&profile.SandboxClasses, "sandbox-classes", "", "ate-setup --sandbox-classes (default gvisor,microvm)")
	f.StringVar(&profile.ImageRepo, "image-repo", "", "registry path of the Substrate release images (default the pinned public path)")
	f.StringVar(&profile.PostgresStorageClass, "postgres-storage-class", "", "StorageClass of the bundled PostgreSQL volume (ate-setup --ateapi-postgres-storage-class); needed on a cluster without a default StorageClass")
	f.StringVar(&profile.SetupCSI, "setup-csi", "", "ate-setup --setup-csi: also install a CSI driver (nfs, hostpath, both or none; default none)")
	f.StringVar(&profile.ExpectedJWTIssuer, "expected-jwt-issuer", "", "service-account issuer Substrate's api server trusts (ate-setup --ateapi-expected-jwt-issuer); default is the issuer in the API server's discovery document. "+
		"Only an override: it must equal the iss of the cluster's tokens and does not make an unroutable issuer reachable")
	f.StringVar(&platform, "platform", "", "kind of cluster: generic (any Kubernetes cluster: an in-cluster object store, gvisor sandboxes, no docker on this host), gke (GCS and a Google service account) or kind (a local kind cluster). "+
		"Default: kind when every node is a kind node, else generic; gke is never detected")
	f.BoolVar(&kind, "kind", false, "deprecated: use --platform kind")
	_ = f.MarkDeprecated("kind", "use --platform kind")
	f.StringVar(&profile.GVisorMirror, "gvisor-mirror", "", "base URL of a mirror of the gVisor release "+substrateinstall.GVisorRelease+" (<base>/"+substrateinstall.GVisorRelease+"/<x86_64|aarch64>/gvisor.tar.zstd); default "+substrateinstall.GVisorDefaultMirror+". The installer host fetches the tarball and checks its pinned SHA-256")
	f.StringVar(&profile.RustFSStorageClass, "rustfs-storage-class", "", "generic platform: StorageClass of the volume of the in-cluster object store (default: the cluster default class)")
	f.StringVar(&profile.RustFSStorageSize, "rustfs-storage-size", "", "generic platform: size of the object-store volume (default "+substrateinstall.DefaultRustFSStorageSize+")")
	f.StringVar(&profile.PostgresStorageSize, "postgres-storage-size", "", "generic platform: size of the bundled PostgreSQL volume (default "+substrateinstall.DefaultPostgresStorageSize+"); its class is --postgres-storage-class")
	f.StringVar(&profile.GCPProjectID, "gcp-project-id", "", "gke platform: Google Cloud project (ate-setup --gcp-project-id); default PROJECT_ID of the environment")
	f.StringVar(&profile.SnapshotTransferGSAName, "snapshot-transfer-gsa-name", "", "gke platform: Google service account that snapshot transfers run as (ate-setup --snapshot-transfer-gsa-name); default SNAPSHOT_TRANSFER_GSA_NAME of the environment")
	f.BoolVar(&profile.EgressDNSV4Preferred, "egress-dns-v4-preferred", false, "resolve upstream names IPv4-first in the egress gateway (dns_lookup_family V4_PREFERRED instead of ALL). Use it on a cluster without an IPv6 route, where calls can fail at random with 503 \"Network is unreachable\"")
	f.StringVar(&egressCallout, "egress-callout", substrateinstall.CalloutOff,
		"the egress callout step of ADR 0139: off (default) or callout. With callout, atenet-egress asks koinon-gateway's egress callout (the Service <fullname>-gateway-callout "+
			"of the Koinon release) about each request of an actor and refuses it on no answer. Set the chart's gateway.egressCallout.mode to callout first, and run this again with off before you set it back to off")
	f.IntVar(&egressCalloutPort, "egress-callout-port", 9443, "port of the egress callout Service (the chart's gateway.egressCallout.port)")
	f.StringVar(&clusterDomain, "cluster-domain", "cluster.local", "the cluster's DNS domain (the chart's clusterDomain): atenet-egress resolves the egress callout Service in it")
	f.StringVar(&koinonNamespace, "koinon-namespace", "koinon", "namespace of the Koinon release: the installer makes its provisioner an owner in Substrate's global access policy (ADR 0128) and puts agentd's SPIFFE ID (this namespace, <fullname>-agentd) on the atenet router's allow-list (issue #1446)")
	// The release names the ServiceAccounts of the provisioner and of agentd (issue #1446).
	chartNameFlags(f, &koinon, "koinon", "koinon", "the Koinon Helm release")
	f.StringVar(&apiCAFile, "api-ca-file", "", "PEM CA that verifies ate-api-server's certificate; default is the ClusterTrustBundle of Substrate's servicedns signer")
	f.StringVar(&apiTokenFile, "api-token-file", "", "token of a principal that holds the global owner role in Substrate, for an install whose bootstrap owners are not ate-client; default is a token minted for ate-client")
	mustRequire(install, "substrate-source")
	mustRequire(install, "kubeconfig")
	mustRequire(install, "context")
	mustRequire(install, "storage-bucket")
	cmd.AddCommand(install)
	cmd.AddCommand(newSubstrateAdoptCommand())
	return cmd
}

// newSubstrateAdoptCommand is "koinon-api substrate adopt": the explicit takeover of the atespaces of an install
// (issue #1548, ADR 0128 amendment).
func newSubstrateAdoptCommand() *cobra.Command {
	var kubeconfig, kubeContext, namespace, markSecret, apiTokenFile, apiCAFile, fromNamespace string
	// to and from name the objects of this install's release and of the release it replaces.
	var to, from substrateauthz.ChartNames
	var yes bool
	cmd := &cobra.Command{
		Use:   "adopt",
		Short: "Take over the atespaces of this install's mark: write this install's access policy over a policy of another install",
		Long: "Each Koinon install gives its Substrate atespaces names that carry its install mark's owner ID, and its provisioner never writes over " +
			"an access policy that names another install's ServiceAccounts. Run adopt when the install that made the atespaces is gone (deleted, not paused) and " +
			"this install holds the same install mark (the old koinon-install-mark Secret, put back as the backup guide says). It lists the atespaces whose " +
			"name carries the mark's owner ID and writes this release's editor (reconciler) and viewer (agentd) over their policies. It acts as the " +
			"installer's Substrate owner, never through the provisioner's HTTP interface. Name the install it replaces with --from-namespace and " +
			"--from-release: adopt overwrites only a policy whose ServiceAccount members are exactly that install's reconciler and agentd, and refuses " +
			"the whole takeover, with no write, when a policy names any other ServiceAccount. A release installed with the chart's nameOverride or " +
			"fullnameOverride needs the same value in --koinon-name-override or --koinon-fullname-override (and --from-name-override or " +
			"--from-fullname-override for the install it replaces). Adopt refuses, with no write, when this install's reconciler or agentd " +
			"ServiceAccount does not exist. It first prints the members it will replace; without " +
			"--yes it writes nothing and exits non-zero. It never prompts. Run it only after you have checked that the other install is gone: " +
			"two installs that hold one mark and one policy fight over it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rc, err := restConfigContext(kubeconfig, kubeContext)
			if err != nil {
				return err
			}
			kube, err := kubernetes.NewForConfig(rc)
			if err != nil {
				return err
			}
			if markSecret == "" {
				markSecret = to.Component("install-mark")
			}
			sec, err := kube.CoreV1().Secrets(namespace).Get(cmd.Context(), markSecret, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("read the install mark Secret %s/%s: %w", namespace, markSecret, err)
			}
			mark := strings.TrimSpace(string(sec.Data["token"]))
			inst := &substrateinstall.Installer{
				Kube: kube, Checker: &preflight.Checker{}, Kubeconfig: kubeconfig, Context: kubeContext, Out: cmd.OutOrStdout(),
				APITokenFile: apiTokenFile, APICAFile: apiCAFile,
			}
			if fromNamespace == namespace && from.Fullname() == to.Fullname() {
				return fmt.Errorf("adopt: --from-namespace and --from-release name this install; name the install it replaces")
			}
			a := substrateinstall.AdoptReleases(namespace, to, fromNamespace, from)
			a.Mark, a.Yes = mark, yes
			names, err := inst.AdoptAtespaces(cmd.Context(), a)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d atespace(s) adopted\n", len(names))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig file (required: adopt does not act on the ambient current context)")
	f.StringVar(&kubeContext, "context", "", "kubeconfig context (required)")
	f.StringVar(&namespace, "koinon-namespace", "koinon", "namespace of the Koinon release that takes the atespaces over")
	chartNameFlags(f, &to, "koinon", "koinon", "the Koinon Helm release that takes the atespaces over")
	f.StringVar(&markSecret, "install-mark-secret", "", "name of the install mark Secret (the chart's installMark.existingSecret, if set); default the release's <fullname>-install-mark")
	f.StringVar(&apiCAFile, "api-ca-file", "", "PEM CA that verifies ate-api-server's certificate; default is the ClusterTrustBundle of Substrate's servicedns signer")
	f.StringVar(&apiTokenFile, "api-token-file", "", "token of a principal that holds the global owner role in Substrate; default is a token minted for ate-client")
	f.StringVar(&fromNamespace, "from-namespace", "", "namespace of the install that is gone, whose atespaces this install takes over (required)")
	chartNameFlags(f, &from, "from", "", "the Koinon Helm release of the install that is gone")
	f.BoolVar(&yes, "yes", false, "write the policies; without it adopt prints the members it would replace, writes nothing and exits non-zero")
	mustRequire(cmd, "kubeconfig")
	mustRequire(cmd, "context")
	mustRequire(cmd, "from-namespace")
	mustRequire(cmd, "from-release")
	return cmd
}

// chartNameFlags adds --<prefix>-release, --<prefix>-name-override and --<prefix>-fullname-override, the values
// that name the objects of a Helm release of the Koinon chart (substrateauthz.ChartNames). Pass the overrides that
// the release was installed with (its nameOverride and fullnameOverride values), or the names do not match its
// ServiceAccounts.
func chartNameFlags(f *pflag.FlagSet, n *substrateauthz.ChartNames, prefix, release, what string) {
	usage := "name of " + what + "; with the chart's default names its objects are <release>-<component>, or <release>-koinon-<component> when the release name has no \"koinon\" in it"
	if release == "" {
		usage += " (required)"
	}
	f.StringVar(&n.Release, prefix+"-release", release, usage)
	f.StringVar(&n.NameOverride, prefix+"-name-override", "", "the nameOverride value of "+what+", if it has one")
	f.StringVar(&n.FullnameOverride, prefix+"-fullname-override", "", "the fullnameOverride value of "+what+", if it has one: its objects are then <fullnameOverride>-<component>")
}
