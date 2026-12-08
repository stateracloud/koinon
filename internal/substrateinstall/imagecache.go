// SPDX-License-Identifier: Apache-2.0

package substrateinstall

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/stateracloud/koinon/internal/imagecacheca"
	"github.com/stateracloud/koinon/internal/preflight"
)

// imageCacheTrustPatch is the kustomize patch that makes atelet trust the CA of Koinon's image cache (issue #1191).
//
// atelet pulls actor images through the cache over TLS with Go's default transport, and Substrate v1.0.1 has no CA
// option. Go reads the system roots from /etc/ssl/certs/ca-certificates.crt of the image and then adds every
// certificate file of the directories in SSL_CERT_DIR (crypto/x509 loadOnDiskRoots; proved by a test in
// internal/imagecacheca). So the patch mounts the ConfigMap imagecacheca.ConfigMapName at imagecacheca.MountPath and
// sets SSL_CERT_DIR to it: the public roots of the image stay, the cache CA is added, TLS stays on, and the pod gets
// no new container and no new image, so the admission policy of the Substrate namespace (digest pins, hostPath only for
// the node agent) has nothing new to allow. The ConfigMap is optional: the installer runs before the chart, and the
// chart's hook Job (koinon-api imagecache-ca) fills it and rolls atelet. The ConfigMap holds the public CA certificate
// only, never a key.
//
// Exit condition: Substrate gets a CA option for its image pulls (not asked upstream; Koinon posts nothing there).
func imageCacheTrustPatch(ns string) koinonPatch {
	return koinonPatch{"koinon-atelet-imagecache-ca.yaml", map[string]any{
		"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"name": imagecacheca.DaemonSetName, "namespace": ns},
		"spec":     map[string]any{"template": map[string]any{"spec": imagecacheca.TrustPodSpec()}},
	}}
}

// ApplyKindOverlay writes the corrections that every kind-route install needs, before ate-setup reads the tree: today
// the image cache trust of atelet. The generic platform has it in ApplyGenericOverlay; the kind platform keeps
// upstream's overlay otherwise.
func (p Profile) ApplyKindOverlay(dir, namespace string) error {
	return appendKindPatches(filepath.Join(dir, filepath.FromSlash(kindDir)), []koinonPatch{imageCacheTrustPatch(namespace)})
}

// kindRouteManifests are the files of the pinned tree (relative to the tree root) that name the images ate-setup
// deploys on the kind route: the kind bundle (control plane, router, egress gateway, object store, telemetry) plus
// the two that ate-setup applies on its own, kind/postgres (the database) and pod-certificate-controller.yaml. The third-party
// gateway data plane, the fake data plane and the cloud-sql proxy are other routes and not listed.
var kindRouteManifests = []string{
	"manifests/ate-install/ate-api-server.yaml",
	"manifests/ate-install/ate-controller.yaml",
	"manifests/ate-install/ate-idp-server.yaml",
	"manifests/ate-install/atelet.yaml",
	"manifests/ate-install/atenet-egress.yaml",
	"manifests/ate-install/atenet-router.yaml",
	"manifests/ate-install/pod-certificate-controller.yaml",
	"manifests/ate-install/postgres/postgres.yaml",
	"manifests/ate-install/kind/otel-collector.yaml",
	"manifests/ate-install/kind/prometheus.yaml",
	"manifests/ate-install/kind/rustfs.yaml",
}

const (
	// koImagePrefix starts the image field of a component that the pinned release publishes (ate-setup rewrites it to
	// <image-repo>/<last path element>:<image-tag>@<digest>, images.ImageName in Substrate).
	koImagePrefix = "ko://go.ate.dev/substrate/"
	// envoyImagePlaceholder is the image field of the Envoy routers and gateways; ate-setup replaces it with the
	// release image envoy-dataplane (images.EnvoyDataplane).
	envoyImagePlaceholder = "${ENVOY_DATAPLANE_IMAGE}"
	envoyImageName        = "envoy-dataplane"
)

// imageField matches an `image:` field of a manifest, with or without a list dash.
var imageField = regexp.MustCompile(`(?m)^\s*(?:-\s+)?image:\s*["']?([^\s"'#]+)`)

// KindPreloadImages is the list of images that ate-setup deploys on the kind route at the pin, read from the exported
// tree at dir: the release images at <image repo>:<pinned version> and the third-party images as the manifests name
// them. The result is sorted and has no duplicates.
//
// Issue #1635: ate-setup waits 60 s for each rollout (--rollout-timeout), and a node that pulls ghcr.io for the first
// time needs 45 s and more for one image (merge queue run 46888892091: replica 2 of ate-api-server started after the
// deadline). The installer therefore pulls every image into the node first (PreloadKindImages), and ate-setup finds
// them there: it pins the tag to the digest the tag names, and containerd keeps the digest of a pull by tag.
func (p Profile) KindPreloadImages(dir string) ([]string, error) {
	repo := p.ImageRepo
	if repo == "" {
		repo = preflight.SubstratePinnedImageRepo
	}
	set := map[string]bool{}
	for _, rel := range kindRouteManifests {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))) //nolint:gosec // inside the exported tree the installer made
		if err != nil {
			return nil, fmt.Errorf("the pinned tree no longer holds %s, so the image list of the kind route needs a review: %w", rel, err)
		}
		for _, m := range imageField.FindAllStringSubmatch(string(raw), -1) {
			switch ref := m[1]; {
			case ref == envoyImagePlaceholder:
				set[repo+"/"+envoyImageName+":"+PinnedVersion] = true
			case strings.HasPrefix(ref, koImagePrefix):
				set[repo+"/"+path.Base(strings.TrimPrefix(ref, koImagePrefix))+":"+PinnedVersion] = true
			case strings.Contains(ref, "$") || strings.Contains(ref, "://"):
				return nil, fmt.Errorf("%s names the image %q, which the installer cannot pre-pull", rel, ref)
			default:
				set[ref] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(set)), nil
}

// kindNodes returns the kind nodes of the cluster as container runtime, container name pairs, read from the
// providerID of each node (kind://<provider>/<cluster>/<node>; the container of a node has the name of the node).
func (i *Installer) kindNodes(ctx context.Context) ([][2]string, error) {
	nodes, err := i.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out [][2]string
	for _, n := range nodes.Items {
		rest, ok := strings.CutPrefix(n.Spec.ProviderID, kindProviderPrefix)
		provider, _, _ := strings.Cut(rest, "/")
		if !ok || (provider != "docker" && provider != "podman") {
			return nil, fmt.Errorf("node %s has providerID %q, not a docker or podman kind node", n.Name, n.Spec.ProviderID)
		}
		out = append(out, [2]string{provider, n.Name})
	}
	return out, nil
}

// preloadParallel is the number of image pulls that run at the same time in a node.
const preloadParallel = 8

// PreloadKindImages pulls the images of KindPreloadImages into every kind node with the crictl of the node, before
// ate-setup runs (issue #1635). The pulls run in parallel inside the node, and the node keeps the images, so the
// rollouts of ate-setup start with no pull. A failure is a warning, not an error: ate-setup then pulls the image
// itself, as it did before, and the 60 s wait of ate-setup stays the check.
func (i *Installer) PreloadKindImages(ctx context.Context, dir string) {
	warn := func(err error) {
		_, _ = fmt.Fprintf(i.Out, "warning: the images of Substrate are not preloaded into the kind nodes (ate-setup pulls them, and its 60 s rollout wait may be too short): %v\n", err)
	}
	images, err := i.Profile.KindPreloadImages(dir)
	if err != nil {
		warn(err)
		return
	}
	nodes, err := i.kindNodes(ctx)
	if err != nil {
		warn(err)
		return
	}
	for _, n := range nodes {
		runtime, node := n[0], n[1]
		_, _ = fmt.Fprintf(i.Out, "preloading %d Substrate images into the kind node %s\n", len(images), node)
		args := append([]string{"exec", node, "sh", "-c", fmt.Sprintf(`printf '%%s\n' "$@" | xargs -P %d -n 1 crictl pull`, preloadParallel), "sh"}, images...)
		if err := i.Runner.Run(ctx, "", runtime, args, nil, i.Out); err != nil {
			warn(fmt.Errorf("node %s: %w", node, err))
		}
	}
}
