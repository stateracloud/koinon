// SPDX-License-Identifier: Apache-2.0

package substrateinstall_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/stateracloud/koinon/internal/substrateinstall"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// fakeBody stands for the tarball: the pin of the tests is its SHA-256 (PinGVisorForTest).
var fakeBody = append([]byte{0x28, 0xb5, 0x2f, 0xfd}, "koinon_test_not-a-real-tarball"...)

type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    []string
	// downErr is returned by every call: the object store is down.
	downErr error
	// putErr is returned by Put only.
	putErr error
}

func newStore() *fakeStore { return &fakeStore{objects: map[string][]byte{}} }

func (s *fakeStore) Digest(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downErr != nil {
		return "", false, s.downErr
	}
	b, ok := s.objects[key]
	if !ok {
		return "", false, nil
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), true, nil
}

func (s *fakeStore) Put(_ context.Context, key string, r io.Reader, size int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downErr != nil {
		return s.downErr
	}
	if s.putErr != nil {
		return s.putErr
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return errors.New("size differs from the bytes")
	}
	s.objects[key] = b
	s.puts = append(s.puts, key)
	return nil
}

type fakeFetcher struct {
	body  []byte
	err   error
	calls []string
}

func (f *fakeFetcher) Open(_ context.Context, url string) (io.ReadCloser, error) {
	f.calls = append(f.calls, url)
	if f.err != nil {
		return nil, f.err
	}
	return io.NopCloser(bytes.NewReader(f.body)), nil
}

func stageEnv(t *testing.T) (*fakeStore, *fakeFetcher) {
	t.Helper()
	substrateinstall.PinGVisorForTest(t, fakeBody)
	return newStore(), &fakeFetcher{body: fakeBody}
}

func TestFirstStageUploadsEveryArchitectureAfterTheDigestCheck(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	res, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.Uploaded).To(ConsistOf("amd64", "arm64"))
	g.Expect(res.Present).To(BeEmpty())
	g.Expect(store.puts).To(ConsistOf(substrateinstall.GVisorKey("amd64"), substrateinstall.GVisorKey("arm64")))
	g.Expect(fetch.calls).To(ConsistOf(
		"https://storage.googleapis.com/gvisor/releases/release/"+substrateinstall.GVisorRelease+"/x86_64/gvisor.tar.zstd",
		"https://storage.googleapis.com/gvisor/releases/release/"+substrateinstall.GVisorRelease+"/aarch64/gvisor.tar.zstd"))
	// The key has the digest, and no segment "atespaces": atelet's plugin refuses assets under a snapshot location.
	for _, a := range res.Assets {
		g.Expect(a.Key).To(Equal("gvisor-assets/" + a.Arch + "/" + a.SHA256 + ".tar.zst"))
		g.Expect(a.Key).To(HaveSuffix(".tar.zst"), "atelet chooses the archive format from the suffix")
		g.Expect(strings.Split(a.Key, "/")).NotTo(ContainElement("atespaces"))
	}
}

func TestRepeatStageFetchesAndWritesNothing(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	store.puts, fetch.calls = nil, nil
	res, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.Present).To(ConsistOf("amd64", "arm64"))
	g.Expect(res.Uploaded).To(BeEmpty())
	g.Expect(store.puts).To(BeEmpty())
	g.Expect(fetch.calls).To(BeEmpty(), "an object with the pinned digest is not fetched again")
}

// archiveBodies has one fake body for each format that atelet knows. The bodies are not real archives: only the
// magic numbers are real.
func archiveBodies() map[string][]byte {
	tar := make([]byte, 512)
	copy(tar[257:], "ustar")
	return map[string][]byte{
		".tar.gz":  append([]byte{0x1f, 0x8b}, "koinon_test_not-a-real-tarball"...),
		".tar.bz2": append([]byte("BZh9"), "koinon_test_not-a-real-tarball"...),
		".tar.zst": fakeBody,
		".tar":     tar,
	}
}

func TestTheKeyAndTheSandboxConfigURLEndInTheSuffixOfTheRealFormat(t *testing.T) {
	for suffix, body := range archiveBodies() {
		t.Run(suffix, func(t *testing.T) {
			g := NewWithT(t)
			substrateinstall.PinGVisorForTest(t, body)
			store, fetch := newStore(), &fakeFetcher{body: body}
			res, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
			g.Expect(err).NotTo(HaveOccurred())
			for _, a := range res.Assets {
				g.Expect(a.Key).To(Equal("gvisor-assets/" + a.Arch + "/" + a.SHA256 + suffix))
			}
			dyn, get := sandboxConfigClient()
			_, err = substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", res.Assets)
			g.Expect(err).NotTo(HaveOccurred())
			for _, a := range res.Assets {
				g.Expect(toJSON(t, get(t))).To(ContainSubstring(`"s3://snapshots/` + a.Key + `"`))
			}
			// A re-run finds the object under its suffix and writes nothing.
			store.puts, fetch.calls = nil, nil
			res, err = substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.Present).To(ConsistOf("amd64", "arm64"))
			g.Expect(store.puts).To(BeEmpty())
			g.Expect(fetch.calls).To(BeEmpty())
		})
	}
}

func TestAPlainTarWhoseFirstNameLooksLikeAnotherMagicNumberIsStillTar(t *testing.T) {
	g := NewWithT(t)
	tar := make([]byte, 512)
	copy(tar, "BZh")
	copy(tar[257:], "ustar")
	suffix, err := substrateinstall.ArchiveSuffix(tar)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(suffix).To(Equal(".tar"))
}

func TestAnUnknownArchiveFormatIsAnErrorAndNothingIsWritten(t *testing.T) {
	g := NewWithT(t)
	body := []byte("koinon_test_not-an-archive")
	substrateinstall.PinGVisorForTest(t, body)
	store, fetch := newStore(), &fakeFetcher{body: body}
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(substrateinstall.ErrUnknownArchive))
	g.Expect(store.puts).To(BeEmpty())
	_, err = substrateinstall.ArchiveSuffix(nil)
	g.Expect(err).To(MatchError(substrateinstall.ErrUnknownArchive))
}

func TestAnObjectOfAnotherDigestUnderAnotherSuffixIsAnError(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	key := strings.TrimSuffix(substrateinstall.GVisorKey("amd64"), ".tar.zst") + ".tar.gz"
	store.objects[key] = []byte("not the tarball")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(substrateinstall.ErrDigestMismatch))
	g.Expect(store.puts).To(BeEmpty())
}

func TestAKeyStagedWithoutTheSuffixIsLeftAloneAndTheNewKeyIsStaged(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	newKey := substrateinstall.GVisorKey("amd64")
	oldKey := strings.TrimSuffix(newKey, ".tar.zst")
	g.Expect(oldKey).NotTo(Equal(newKey))
	store.objects[oldKey] = fakeBody // staged by the code before the fix
	res, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.Uploaded).To(ConsistOf("amd64", "arm64"))
	g.Expect(store.objects).To(HaveKey(newKey))
	g.Expect(store.objects).To(HaveKey(oldKey), "the installer does not delete the old object")
	g.Expect(store.puts).NotTo(ContainElement(oldKey))
	// A second run is a no-op.
	store.puts, fetch.calls = nil, nil
	res, err = substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.Present).To(ConsistOf("amd64", "arm64"))
	g.Expect(store.puts).To(BeEmpty())
	g.Expect(fetch.calls).To(BeEmpty())
}

func TestAnObjectWithAnotherDigestIsAnErrorAndNeverOverwritten(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	key := substrateinstall.GVisorKey("amd64")
	store.objects[key] = []byte("not the tarball")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(substrateinstall.ErrDigestMismatch))
	g.Expect(err).To(MatchError(ContainSubstring(key)))
	g.Expect(store.puts).To(BeEmpty())
	g.Expect(fetch.calls).To(BeEmpty())
	g.Expect(store.objects[key]).To(Equal([]byte("not the tarball")))
}

func TestADownloadWithAnotherDigestIsNotWrittenToTheStore(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	fetch.body = []byte("a changed mirror")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "https://mirror.example.com/gvisor/?token=koinon_test_not-a-real-token", io.Discard)
	g.Expect(err).To(MatchError(substrateinstall.ErrDigestMismatch))
	g.Expect(err.Error()).NotTo(ContainSubstring("koinon_test_not-a-real-token"))
	g.Expect(store.puts).To(BeEmpty())
	g.Expect(store.objects).To(BeEmpty())
}

func TestAMirrorSuppliesTheTarballFromItsOwnBase(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "https://mirror.example.com/gvisor/", io.Discard)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(fetch.calls).To(ConsistOf(
		"https://mirror.example.com/gvisor/"+substrateinstall.GVisorRelease+"/x86_64/gvisor.tar.zstd",
		"https://mirror.example.com/gvisor/"+substrateinstall.GVisorRelease+"/aarch64/gvisor.tar.zstd"))
}

func TestObjectStoreDownIsAnErrorBeforeAnyFetch(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	store.downErr = errors.New("connection refused")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(ContainSubstring("connection refused")))
	g.Expect(fetch.calls).To(BeEmpty())
}

func TestAFailedWriteIsAnError(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	store.putErr = errors.New("bucket is read-only")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(ContainSubstring("bucket is read-only")))
}

func TestAnUnreachableSourceNamesTheMirrorFlag(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	fetch.err = errors.New("no route to host")
	_, err := substrateinstall.StageGVisor(t.Context(), store, fetch, "", io.Discard)
	g.Expect(err).To(MatchError(And(ContainSubstring("no route to host"), ContainSubstring("--gvisor-mirror"))))
	g.Expect(store.puts).To(BeEmpty())
}

var sandboxConfigGVR = schema.GroupVersionResource{Group: "ate.dev", Version: "v1", Resource: "sandboxconfigs"}

func sandboxConfigClient(objs ...runtime.Object) (*dynamicfake.FakeDynamicClient, func(t *testing.T) *unstructured.Unstructured) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{sandboxConfigGVR: "SandboxConfigList"}, objs...)
	return dyn, func(t *testing.T) *unstructured.Unstructured {
		t.Helper()
		u, err := dyn.Resource(sandboxConfigGVR).Get(t.Context(), substrateinstall.GVisorSandboxConfigName, metav1.GetOptions{})
		NewWithT(t).Expect(err).NotTo(HaveOccurred())
		return u
	}
}

func stagedAssets() []substrateinstall.StagedAsset {
	return []substrateinstall.StagedAsset{
		{Arch: "amd64", Key: "gvisor-assets/amd64/" + strings.Repeat("a", 64) + ".tar.zst", SHA256: strings.Repeat("a", 64)},
		{Arch: "arm64", Key: "gvisor-assets/arm64/" + strings.Repeat("b", 64) + ".tar.zst", SHA256: strings.Repeat("b", 64)},
	}
}

func TestTheSandboxConfigHasAnS3URLAndTheSameDigestForEachArchitecture(t *testing.T) {
	g := NewWithT(t)
	dyn, get := sandboxConfigClient()
	changed, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeTrue())
	cfg := get(t)
	g.Expect(cfg.GetAnnotations()).To(HaveKeyWithValue("sandboxconfig.ate.dev/is-class-default", "true"))
	class, _, _ := unstructured.NestedString(cfg.Object, "spec", "sandboxClass")
	g.Expect(class).To(Equal("gvisor"))
	versions, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "versions")
	g.Expect(versions).To(HaveLen(1))
	v := versions[0].(map[string]any)
	def, _, _ := unstructured.NestedString(cfg.Object, "spec", "defaultVersion")
	g.Expect(def).To(Equal(v["name"]))
	g.Expect(v["name"]).To(MatchRegexp(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`))
	g.Expect(v["state"]).To(Equal("Enabled"))
	assets := v["assets"].(map[string]any)
	for arch, ch := range map[string]string{"amd64": "a", "arm64": "b"} {
		a := assets[arch].(map[string]any)["gvisor"].(map[string]any)
		g.Expect(a["url"]).To(Equal("s3://snapshots/gvisor-assets/" + arch + "/" + strings.Repeat(ch, 64) + ".tar.zst"))
		g.Expect(a["url"]).To(HaveSuffix(".tar.zst"))
		g.Expect(a["sha256"]).To(Equal(strings.Repeat(ch, 64)))
	}
	// Nothing in the SandboxConfig points at the internet.
	g.Expect(cfg.Object).NotTo(HaveKey("status"))
	g.Expect(strings.Contains(strings.ToLower(toJSON(t, cfg)), "gs://")).To(BeFalse())
}

func toJSON(t *testing.T, u *unstructured.Unstructured) string {
	t.Helper()
	b, err := u.MarshalJSON()
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func TestApplyingTheSameSandboxConfigTwiceChangesNothing(t *testing.T) {
	g := NewWithT(t)
	dyn, _ := sandboxConfigClient()
	_, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	dyn.ClearActions()
	changed, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeFalse())
	for _, a := range dyn.Actions() {
		g.Expect(a.GetVerb()).To(BeElementOf("get"), "a repeat run only reads")
	}
}

func TestAVersionFromBeforeTheSuffixIsReplacedInPlace(t *testing.T) {
	g := NewWithT(t)
	dyn, get := sandboxConfigClient()
	legacy := stagedAssets()
	for i := range legacy {
		legacy[i].Key = strings.TrimSuffix(legacy[i].Key, ".tar.zst")
	}
	_, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", legacy)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(toJSON(t, get(t))).NotTo(ContainSubstring(".tar.zst"))
	changed, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeTrue())
	cfg := get(t)
	versions, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "versions")
	g.Expect(versions).To(HaveLen(1))
	g.Expect(toJSON(t, cfg)).To(ContainSubstring("s3://snapshots/gvisor-assets/amd64/" + strings.Repeat("a", 64) + ".tar.zst"))
	changed, err = substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeFalse())
}

func TestASuffixLessVersionWithAnotherDigestOrBucketIsNeverRewritten(t *testing.T) {
	g := NewWithT(t)
	for name, mutate := range map[string]func(*[]substrateinstall.StagedAsset) string{
		"another digest": func(a *[]substrateinstall.StagedAsset) string {
			(*a)[0].SHA256 = strings.Repeat("c", 64)
			return "snapshots"
		},
		"another bucket": func(*[]substrateinstall.StagedAsset) string { return "other-bucket" },
	} {
		dyn, _ := sandboxConfigClient()
		legacy := stagedAssets()
		for i := range legacy {
			legacy[i].Key = strings.TrimSuffix(legacy[i].Key, ".tar.zst")
		}
		bucket := mutate(&legacy)
		_, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, bucket, legacy)
		g.Expect(err).NotTo(HaveOccurred(), name)
		_, err = substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
		g.Expect(err).To(MatchError(substrateinstall.ErrDigestMismatch), name)
	}
}

func TestANewReleaseAddsAVersionAndKeepsTheOldOne(t *testing.T) {
	g := NewWithT(t)
	old := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ate.dev/v1", "kind": "SandboxConfig",
		"metadata": map[string]any{"name": substrateinstall.GVisorSandboxConfigName},
		"spec": map[string]any{"sandboxClass": "gvisor", "defaultVersion": "gvisor-20260101-0", "versions": []any{
			map[string]any{"name": "gvisor-20260101-0", "state": "Enabled", "assets": map[string]any{}},
		}},
	}}
	dyn, get := sandboxConfigClient(old)
	changed, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeTrue())
	cfg := get(t)
	versions, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "versions")
	g.Expect(versions).To(HaveLen(2))
	def, _, _ := unstructured.NestedString(cfg.Object, "spec", "defaultVersion")
	g.Expect(def).To(Equal(versions[1].(map[string]any)["name"]))
	g.Expect(cfg.GetAnnotations()).To(HaveKeyWithValue("sandboxconfig.ate.dev/is-class-default", "true"))
}

// A gVisor release that the pinned Substrate disables (GHSA fixes in a newer release) is disabled in the Koinon config too.
// The version stays in the list: it is never removed, only its state changes.
func TestAReleaseDisabledUpstreamIsDisabled(t *testing.T) {
	g := NewWithT(t)
	old := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ate.dev/v1", "kind": "SandboxConfig",
		"metadata": map[string]any{"name": substrateinstall.GVisorSandboxConfigName},
		"spec": map[string]any{"sandboxClass": "gvisor", "defaultVersion": "gvisor-20261102-0", "versions": []any{
			map[string]any{"name": "gvisor-20261102-0", "state": "Enabled", "assets": map[string]any{"amd64": map[string]any{}}},
			map[string]any{"name": "gvisor-20260101-0", "state": "Enabled", "assets": map[string]any{}},
		}},
	}}
	dyn, get := sandboxConfigClient(old)
	changed, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeTrue())
	versions, _, _ := unstructured.NestedSlice(get(t).Object, "spec", "versions")
	g.Expect(versions).To(HaveLen(3))
	state := map[string]any{}
	for _, v := range versions {
		state[v.(map[string]any)["name"].(string)] = v.(map[string]any)["state"]
	}
	g.Expect(state).To(Equal(map[string]any{
		"gvisor-20261102-0": "Disabled",
		"gvisor-20260101-0": "Enabled", // the pinned Substrate does not disable it
		"gvisor-" + strings.ReplaceAll(substrateinstall.GVisorRelease, ".", "-"): "Enabled",
	}))
	g.Expect(versions[0].(map[string]any)["assets"]).To(Equal(map[string]any{"amd64": map[string]any{}}), "the assets stay")
	changed, err = substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(changed).To(BeFalse(), "a second run changes nothing")
}

func TestAVersionWithOtherAssetsIsNeverRewritten(t *testing.T) {
	g := NewWithT(t)
	dyn, _ := sandboxConfigClient()
	_, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).NotTo(HaveOccurred())
	other := stagedAssets()
	other[0].SHA256 = strings.Repeat("c", 64)
	dyn.ClearActions()
	_, err = substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", other)
	g.Expect(err).To(MatchError(substrateinstall.ErrDigestMismatch))
	for _, a := range dyn.Actions() {
		g.Expect(a.GetVerb()).NotTo(BeElementOf("update", "create", "patch"))
	}
}

func TestSandboxConfigWriteErrorsAreReported(t *testing.T) {
	g := NewWithT(t)
	dyn, _ := sandboxConfigClient()
	dyn.PrependReactor("create", "sandboxconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New(`no matches for kind "SandboxConfig"`)
	})
	_, err := substrateinstall.ApplySandboxConfig(t.Context(), dyn, "snapshots", stagedAssets())
	g.Expect(err).To(MatchError(ContainSubstring("no matches for kind")))
}

// The Go pin and hack/versions.env are two copies of one release: they must agree.
func TestThePinMatchesVersionsEnv(t *testing.T) {
	g := NewWithT(t)
	raw, err := os.ReadFile("../../hack/versions.env")
	g.Expect(err).NotTo(HaveOccurred())
	val := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `=(.+)$`).FindSubmatch(raw)
		g.Expect(m).NotTo(BeNil(), name)
		return string(m[1])
	}
	g.Expect(val("GVISOR_VERSION")).To(Equal(substrateinstall.GVisorRelease))
	g.Expect(val("GVISOR_SHA256_AMD64")).To(Equal(substrateinstall.GVisorSHA256AMD64))
	g.Expect(val("GVISOR_SHA256_ARM64")).To(Equal(substrateinstall.GVisorSHA256ARM64))
}

// The pin is the gVisor release of the default version of gvisor-default in the pinned Substrate tree
// (manifests/ate-install/sandboxconfig-gvisor.yaml), with the same checksums. When the Substrate pin moves to a
// release with another default, this fails until the gVisor pin follows.
func TestThePinIsTheDefaultGVisorOfThePinnedTree(t *testing.T) {
	testenv.RequireT(t, substrateSource, gitBinary)
	g := NewWithT(t)
	inst := &substrateinstall.Installer{Runner: execRunner{}, SourceRepo: os.Getenv("KOINON_SUBSTRATE_SOURCE"), Out: io.Discard}
	dir := filepath.Join(t.TempDir(), "src")
	g.Expect(inst.ExportPin(t.Context(), t.TempDir(), dir)).To(Succeed())
	var cfg struct {
		Spec struct {
			DefaultVersion string `json:"defaultVersion"`
			Versions       []struct {
				Name   string `json:"name"`
				State  string `json:"state"`
				Assets map[string]struct {
					GVisor struct {
						URL    string `json:"url"`
						SHA256 string `json:"sha256"`
					} `json:"gvisor"`
				} `json:"assets"`
			} `json:"versions"`
		} `json:"spec"`
	}
	g.Expect(yaml.Unmarshal([]byte(readFile(t, dir, "manifests/ate-install/sandboxconfig-gvisor.yaml")), &cfg)).To(Succeed())
	// Every release that the pinned Substrate disables is in the list that the installer disables.
	release := regexp.MustCompile(`^gs://gvisor/releases/release/([0-9]+\.[0-9]+)/`)
	for _, v := range cfg.Spec.Versions {
		if v.State != "Disabled" {
			continue
		}
		m := release.FindStringSubmatch(v.Assets["amd64"].GVisor.URL)
		g.Expect(m).NotTo(BeNil(), "version %s has a gVisor release URL", v.Name)
		g.Expect(substrateinstall.GVisorDisabledReleases).To(ContainElement(m[1]), "version %s is disabled upstream", v.Name)
	}
	found := false
	for _, v := range cfg.Spec.Versions {
		if v.Name != cfg.Spec.DefaultVersion {
			continue
		}
		found = true
		g.Expect(v.State).To(Equal("Enabled"))
		for arch, want := range map[string]struct{ dir, sha string }{
			"amd64": {"x86_64", substrateinstall.GVisorSHA256AMD64},
			"arm64": {"aarch64", substrateinstall.GVisorSHA256ARM64},
		} {
			a := v.Assets[arch].GVisor
			g.Expect(a.URL).To(Equal("gs://gvisor/releases/release/"+substrateinstall.GVisorRelease+"/"+want.dir+"/gvisor.tar.zstd"), arch)
			g.Expect(a.SHA256).To(Equal(want.sha), arch)
		}
	}
	g.Expect(found).To(BeTrue(), "the default version %q is in the list", cfg.Spec.DefaultVersion)
}

func TestInstallerStagesOnGenericAndSkipsGKE(t *testing.T) {
	g := NewWithT(t)
	store, fetch := stageEnv(t)
	opened := 0
	for platform, want := range map[substrateinstall.Platform]int{substrateinstall.PlatformGKE: 0, substrateinstall.PlatformGeneric: 1} {
		opened = 0
		i, _, _ := setup("37", true, nil)
		i.Profile.Platform = platform
		i.GVisorFetcher = fetch
		i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
			opened++
			return store, func() {}, nil
		}
		dyn, get := sandboxConfigClient()
		i.Dynamic = dyn
		g.Expect(i.EnsureGVisorAssets(t.Context())).To(Succeed())
		g.Expect(opened).To(Equal(want), string(platform))
		if want == 1 {
			cfg := get(t)
			g.Expect(toJSON(t, cfg)).To(ContainSubstring("s3://snapshots/gvisor-assets/amd64/"))
			// The URL of the SandboxConfig is the staged key, with the suffix atelet needs.
			for _, arch := range []string{"amd64", "arm64"} {
				g.Expect(toJSON(t, cfg)).To(ContainSubstring(`"s3://snapshots/` + substrateinstall.GVisorKey(arch) + `"`))
			}
		}
	}
}

func TestInstallerSkipsStagingWithoutTheGVisorClass(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformKind
	i.Profile.SandboxClasses = "microvm"
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		return nil, nil, errors.New("must not open")
	}
	g.Expect(i.EnsureGVisorAssets(t.Context())).To(Succeed())
}

func TestInstallerReportsAnObjectStoreThatIsDown(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformGeneric
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		return nil, nil, errors.New("no running rustfs pod")
	}
	g.Expect(i.EnsureGVisorAssets(t.Context())).To(MatchError(And(ContainSubstring("stage gvisor"), ContainSubstring("no running rustfs pod"))))
}

func TestInstallerWaitsForTheObjectStorePod(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformGeneric
	var out bytes.Buffer
	i.Out = &out
	i.WaitTimeout = 5 * time.Second
	calls := 0
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		calls++
		if calls <= 2 {
			return nil, nil, fmt.Errorf("%w in namespace ate-system", substrateinstall.ErrStoreNotUp)
		}
		return nil, nil, errors.New("store opened")
	}
	err := i.EnsureGVisorAssets(t.Context())
	g.Expect(calls).To(Equal(3))
	g.Expect(err).To(MatchError(ContainSubstring("store opened")))
	g.Expect(strings.Count(out.String(), "waiting for the rustfs pod")).To(Equal(2))
}

func TestInstallerGivesUpWhenTheObjectStorePodNeverComes(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformGeneric
	i.WaitTimeout, i.PollInterval = 50*time.Millisecond, 10*time.Millisecond
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		return nil, nil, fmt.Errorf("%w in namespace ate-system", substrateinstall.ErrStoreNotUp)
	}
	g.Expect(i.EnsureGVisorAssets(t.Context())).To(MatchError(And(
		ContainSubstring("stage gvisor"), ContainSubstring("no running rustfs pod"), ContainSubstring("waited 50ms"))))
}

// timedBucketStore reports a missing bucket until its deadline.
type timedBucketStore struct {
	*fakeStore
	until time.Time
}

func (s *timedBucketStore) Digest(ctx context.Context, key string) (string, bool, error) {
	if time.Now().Before(s.until) {
		return "", false, fmt.Errorf("the bucket %q does not exist: %w", "snapshots", substrateinstall.ErrNoBucket)
	}
	return s.fakeStore.Digest(ctx, key)
}

// The pod wait uses most of the budget; the bucket wait still gets its own full budget.
func TestInstallerGivesTheBucketWaitItsOwnBudget(t *testing.T) {
	g := NewWithT(t)
	base, fetch := stageEnv(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformKind
	i.WaitTimeout, i.PollInterval = 400*time.Millisecond, 5*time.Millisecond
	i.Out = io.Discard
	i.GVisorFetcher = fetch
	podUp := time.Now().Add(300 * time.Millisecond)
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		if time.Now().Before(podUp) {
			return nil, nil, fmt.Errorf("%w in namespace ate-system", substrateinstall.ErrStoreNotUp)
		}
		// The bucket appears 250ms after the pod: past the first budget, inside the second.
		return &timedBucketStore{fakeStore: base, until: podUp.Add(250 * time.Millisecond)}, func() {}, nil
	}
	dyn, _ := sandboxConfigClient()
	i.Dynamic = dyn
	g.Expect(i.EnsureGVisorAssets(t.Context())).To(Succeed())
}

// A cancelled parent context is reported as such, not as a timeout of the wait.
func TestInstallerReportsACancelledContextWhileWaitingForThePod(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformGeneric
	i.WaitTimeout, i.PollInterval = time.Minute, 5*time.Millisecond
	i.Out = io.Discard
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		if calls++; calls == 2 {
			cancel()
		}
		return nil, nil, fmt.Errorf("%w in namespace ate-system", substrateinstall.ErrStoreNotUp)
	}
	err := i.EnsureGVisorAssets(ctx)
	g.Expect(err).To(MatchError(context.Canceled))
	g.Expect(err).To(MatchError(substrateinstall.ErrStoreNotUp))
	g.Expect(err.Error()).NotTo(ContainSubstring("waited"))
}

func TestInstallerDoesNotRetryOtherStoreErrors(t *testing.T) {
	g := NewWithT(t)
	i, _, _ := setup("37", true, nil)
	i.Profile.Platform = substrateinstall.PlatformGeneric
	i.WaitTimeout, i.PollInterval = time.Second, 10*time.Millisecond
	calls := 0
	i.GVisorStore = func(context.Context) (substrateinstall.AssetStore, func(), error) {
		calls++
		return nil, nil, errors.New("read Deployment ate-system/rustfs: forbidden")
	}
	g.Expect(i.EnsureGVisorAssets(t.Context())).To(MatchError(ContainSubstring("forbidden")))
	g.Expect(calls).To(Equal(1))
}

// openClusterStore reports ErrStoreNotUp for a Pending pod and for a Running pod that is not Ready, and
// goes on (to the port-forward, which fails here without a cluster) for a Running and Ready pod.
func TestOpenClusterStoreNeedsARunningReadyPod(t *testing.T) {
	g := NewWithT(t)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "rustfs", Namespace: "ate-system"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "rustfs", Env: []corev1.EnvVar{{Name: "RUSTFS_ACCESS_KEY", Value: "koinon_test_not-a-real-key"}, {Name: "RUSTFS_SECRET_KEY", Value: "koinon_test_not-a-real-secret"}},
		}}}}},
	}
	pod := func(phase corev1.PodPhase, ready corev1.ConditionStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "rustfs-0", Namespace: "ate-system", Labels: map[string]string{"app": "rustfs"}},
			Status:     corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}},
		}
	}
	try := func(p *corev1.Pod) error {
		i, _, _ := setup("37", true, []runtime.Object{dep, p})
		i.Profile.Platform = substrateinstall.PlatformGeneric
		i.WaitTimeout, i.PollInterval = 20*time.Millisecond, 5*time.Millisecond
		i.Kubeconfig = "/nonexistent/kubeconfig"
		return i.EnsureGVisorAssets(t.Context())
	}
	g.Expect(try(pod(corev1.PodPending, corev1.ConditionFalse))).To(MatchError(substrateinstall.ErrStoreNotUp))
	g.Expect(try(pod(corev1.PodRunning, corev1.ConditionFalse))).To(MatchError(substrateinstall.ErrStoreNotUp))
	err := try(pod(corev1.PodRunning, corev1.ConditionTrue))
	g.Expect(err).To(HaveOccurred())
	g.Expect(errors.Is(err, substrateinstall.ErrStoreNotUp)).To(BeFalse())
}
