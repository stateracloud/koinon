// SPDX-License-Identifier: Apache-2.0

package substrateinstall_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/stateracloud/koinon/internal/preflight"
	"github.com/stateracloud/koinon/internal/substrateinstall"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

const (
	release = preflight.SubstratePinnedImageRepo
	tag     = ":" + substrateinstall.PinnedVersion
	ko      = "ko://go.ate.dev/substrate/"
)

// preloadFixture has the shape of the kind route files of the pin: ko references, the Envoy placeholder, a
// digest-pinned third-party image and a list-item image field.
func preloadFixture() map[string]string {
	files := map[string]string{}
	for _, f := range []string{
		"ate-api-server.yaml", "ate-controller.yaml", "ate-idp-server.yaml", "atelet.yaml", "atenet-egress.yaml",
		"atenet-router.yaml", "pod-certificate-controller.yaml", "postgres/postgres.yaml",
		"kind/otel-collector.yaml", "kind/prometheus.yaml", "kind/rustfs.yaml",
	} {
		files["manifests/ate-install/"+f] = "kind: Deployment\n"
	}
	files["manifests/ate-install/ate-api-server.yaml"] = "        image: " + ko + "cmd/objectstore-plugin\n        image: " + ko + "cmd/ateapi\n"
	files["manifests/ate-install/atelet.yaml"] = "      - image: " + ko + "cmd/objectstore-plugin\n        image: " + ko + "cmd/atelet\n"
	files["manifests/ate-install/atenet-router.yaml"] = "        image: " + ko + "cmd/atenet\n        image: ${ENVOY_DATAPLANE_IMAGE}\n"
	files["manifests/ate-install/kind/rustfs.yaml"] = "        image: rustfs/rustfs:1.0.3@sha256:9ca9559533b537d10482fe923288b676ad08f92a7069d9a17327fbae3cab688b # pin\n"
	return files
}

func TestKindPreloadImagesNamesTheReleaseAndThirdPartyImages(t *testing.T) {
	g := NewWithT(t)
	dir := writeTree(t, preloadFixture())
	got, err := substrateinstall.Profile{}.KindPreloadImages(dir)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal([]string{
		release + "/ateapi" + tag,
		release + "/atelet" + tag,
		release + "/atenet" + tag,
		release + "/envoy-dataplane" + tag,
		release + "/objectstore-plugin" + tag, // named twice, listed once
		"rustfs/rustfs:1.0.3@sha256:9ca9559533b537d10482fe923288b676ad08f92a7069d9a17327fbae3cab688b",
	}))

	// A mirror (--image-repo) is where the node pulls from, as ate-setup does.
	got, err = substrateinstall.Profile{ImageRepo: "registry.example.com/mirror"}.KindPreloadImages(dir)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(ContainElement("registry.example.com/mirror/ateapi" + tag))
	g.Expect(got).NotTo(ContainElement(HavePrefix(release)))
}

func TestKindPreloadImagesRefusesATreeThatMovedOrAnImageItCannotName(t *testing.T) {
	g := NewWithT(t)
	files := preloadFixture()
	delete(files, "manifests/ate-install/kind/prometheus.yaml")
	_, err := substrateinstall.Profile{}.KindPreloadImages(writeTree(t, files))
	g.Expect(err).To(MatchError(ContainSubstring("kind/prometheus.yaml")))

	files = preloadFixture()
	files["manifests/ate-install/atelet.yaml"] = "        image: ${OTHER_IMAGE}\n"
	_, err = substrateinstall.Profile{}.KindPreloadImages(writeTree(t, files))
	g.Expect(err).To(MatchError(ContainSubstring("${OTHER_IMAGE}")))
}

func TestPreloadPullsIntoEveryKindNodeAndOnlyWarnsOnAFailure(t *testing.T) {
	g := NewWithT(t)
	i, r, _ := setup("37", true, []runtime.Object{
		kindNode("lab-control-plane", "kind://docker/lab/lab-control-plane"), kindNode("lab-worker", "kind://docker/lab/lab-worker"),
	})
	var out bytes.Buffer
	i.Out = &out
	i.Profile.Platform = substrateinstall.PlatformKind
	dir := writeTree(t, preloadFixture())

	i.PreloadKindImages(t.Context(), dir)
	g.Expect(r.calls).To(HaveLen(2))
	for n, node := range []string{"lab-control-plane", "lab-worker"} {
		c := r.calls[n]
		g.Expect(c[:3]).To(Equal([]string{"docker", "exec", node}))
		g.Expect(c).To(ContainElement(ContainSubstring("crictl pull")))
		g.Expect(c).To(ContainElement(release + "/ateapi" + tag))
	}
	g.Expect(out.String()).NotTo(ContainSubstring("warning"))

	// A failed pull leaves ate-setup to pull the image itself.
	r.err = io.ErrUnexpectedEOF
	i.PreloadKindImages(t.Context(), dir)
	g.Expect(out.String()).To(ContainSubstring("warning: the images of Substrate are not preloaded"))
}

func TestPreloadWarnsWithoutRunningAnythingOnANodeThatIsNotKind(t *testing.T) {
	g := NewWithT(t)
	i, r, _ := setup("37", true, []runtime.Object{kindNode("n1", "talos://omni/abc")})
	var out bytes.Buffer
	i.Out = &out
	i.PreloadKindImages(t.Context(), writeTree(t, preloadFixture()))
	g.Expect(r.calls).To(BeEmpty())
	g.Expect(out.String()).To(ContainSubstring("warning"))
}

// TestKindPreloadImagesMatchThePinnedTree holds the list to what ate-setup deploys at the pin: every image of the
// rendered kind bundle is in the list, and the two more images of the list are the pod certificate controller and
// the database, which ate-setup applies on its own. A Substrate bump that adds an image fails here.
func TestKindPreloadImagesMatchThePinnedTree(t *testing.T) {
	testenv.RequireT(t, substrateSource, kubectlBinary, gitBinary)
	inst := &substrateinstall.Installer{Runner: execRunner{}, SourceRepo: os.Getenv("KOINON_SUBSTRATE_SOURCE"), Out: io.Discard}
	dir := filepath.Join(t.TempDir(), "src")
	if err := inst.ExportPin(t.Context(), t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	got, err := substrateinstall.Profile{}.KindPreloadImages(dir)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]bool{}
	for _, o := range renderKustomize(t, filepath.Join(dir, "manifests/ate-install/kind")).objects {
		for _, list := range []string{"containers", "initContainers"} {
			for _, c := range o.containers(list) {
				ref, _ := c["image"].(string)
				switch {
				case strings.HasPrefix(ref, ko):
					ref = release + "/" + ref[strings.LastIndex(ref, "/")+1:] + tag
				case ref == "${ENVOY_DATAPLANE_IMAGE}":
					ref = release + "/envoy-dataplane" + tag
				}
				want[ref] = true
			}
		}
	}
	if len(want) < 8 {
		t.Fatalf("the rendered kind bundle names %d images, want at least 8: %v", len(want), want)
	}
	extra := []string{}
	for _, ref := range got {
		if !want[ref] {
			extra = append(extra, ref)
		}
		delete(want, ref)
	}
	if len(want) > 0 {
		t.Errorf("images that ate-setup deploys and the preload does not name: %v", want)
	}
	// ate-setup applies these two on its own, outside the kind bundle (kind/postgres is an overlay of its own).
	if !slices.Equal(extra, []string{release + "/podcertcontroller" + tag, "postgres:18-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15"}) {
		t.Errorf("images in the preload list that the kind bundle does not render, besides podcertcontroller and postgres: %v", extra)
	}
}
