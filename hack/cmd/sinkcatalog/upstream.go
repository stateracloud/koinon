// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

// Release is the newest release of an entry's package, as its registry gives it.
type Release struct {
	Version string
	// Digest is the npm integrity (sha512-...) or a wheel sha256 digest that PyPI lists for the release (sha256:...), "-" when the
	// registry gives none.
	Digest string
}

// Registries are the base URLs of the registries; a test points them at a fake.
type Registries struct {
	NPM  string
	PyPI string
}

var defaultRegistries = Registries{NPM: "https://registry.npmjs.org", PyPI: "https://pypi.org"}

// maxVersionBytes is the longest version that an entry line of the report holds.
const maxVersionBytes = 80

// releaseVersionRE is a release version: two to four numbers, then at most a pre-release part and a build part
// of letters and digits (as in semver and PEP 440).
var (
	releaseVersionRE = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){1,3}([.+-]?[A-Za-z0-9]{1,32}(\.[A-Za-z0-9]{1,32}){0,3})?(\+[A-Za-z0-9]{1,32}(\.[A-Za-z0-9]{1,32}){0,3})?$`)
	digestRE         = regexp.MustCompile(`^(sha512-[A-Za-z0-9+/]{86}==|sha256:[0-9a-f]{64}|-)$`)
)

// maxRegistryAnswer bounds what is read from a registry.
const maxRegistryAnswer = 16 << 20

// Latest asks the registry of u for its newest release. The version must look like a release version: it goes on a
// command line next.
func Latest(ctx context.Context, client *http.Client, reg Registries, u sinkcatalog.Upstream) (Release, error) {
	var r Release
	switch u.Registry {
	case sinkcatalog.RegistryNPM:
		var a struct {
			Version string `json:"version"`
			Dist    struct {
				Integrity string `json:"integrity"`
			} `json:"dist"`
		}
		if err := getJSON(ctx, client, reg.NPM+"/"+url.PathEscape(u.Package)+"/latest", &a); err != nil {
			return r, err
		}
		r = Release{Version: a.Version, Digest: a.Dist.Integrity}
		// An integrity value can list more than one hash (Subresource Integrity); the sha512 one is the digest.
		for _, f := range strings.Fields(a.Dist.Integrity) {
			if strings.HasPrefix(f, "sha512-") {
				r.Digest = f
				break
			}
		}
	case sinkcatalog.RegistryPyPI:
		var a struct {
			Info struct {
				Version string `json:"version"`
			} `json:"info"`
			URLs []struct {
				PackageType string `json:"packagetype"`
				Digests     struct {
					SHA256 string `json:"sha256"`
				} `json:"digests"`
			} `json:"urls"`
		}
		if err := getJSON(ctx, client, reg.PyPI+"/pypi/"+url.PathEscape(u.Package)+"/json", &a); err != nil {
			return r, err
		}
		r.Version = a.Info.Version
		for _, f := range a.URLs {
			if f.PackageType == "bdist_wheel" && f.Digests.SHA256 != "" {
				r.Digest = "sha256:" + f.Digests.SHA256
				break
			}
		}
	default:
		return r, fmt.Errorf("registry %q", u.Registry)
	}
	if len(r.Version) > maxVersionBytes || !releaseVersionRE.MatchString(r.Version) {
		return Release{}, fmt.Errorf("%s %s: the newest version %q does not look like a release version", u.Registry, u.Package, r.Version)
	}
	// A release with no digest has "-". A digest that the registry gave in another form fails the entry, so that
	// the issue of the entry shows it.
	switch {
	case r.Digest == "":
		r.Digest = "-"
	case r.Digest == "-" || !digestRE.MatchString(r.Digest):
		return Release{}, fmt.Errorf("%s %s: the newest release has a digest of a form the check does not take", u.Registry, u.Package)
	}
	return r, nil
}

func getJSON(ctx context.Context, client *http.Client, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req) // #nosec G107 G704 -- the registry base is fixed; the package name comes from the catalog
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxRegistryAnswer)).Decode(v)
}

// The images the servers run in, pinned by digest. Re-pin with: docker buildx imagetools inspect <name:tag>.
const (
	nodeImage   = "node:22-slim@sha256:bb1bfa8eeb0ecbb463fc52f1b689d147b73f53cc57ab6cf0d22eb27504e27070"
	pythonImage = "python:3.12-slim@sha256:12316debbfb86890f6b2d825820612741ba527ad5a44e3902759141d572bfe8f"
)

// pypiScript installs the release in a new virtual environment in /tmp and starts its command; the package and the
// command come as arguments ($1, $2), not as script text. pip writes to stderr only: stdout is the MCP stream.
const pypiScript = `python -m venv /tmp/venv >&2 && /tmp/venv/bin/pip install --quiet --no-cache-dir --disable-pip-version-check "$1" >&2 && exec /tmp/venv/bin/"$2"`

// ContainerCommand is the docker command line that runs exactly version of an entry's package over stdio in a
// container named name: as an unprivileged user, with no capabilities, a read-only root, no volume and no
// environment of the host. Only the entry's env and fixed settings reach it.
func ContainerCommand(name string, u sinkcatalog.Upstream, version string) ([]string, error) {
	if !releaseVersionRE.MatchString(version) {
		return nil, fmt.Errorf("version %q does not look like a release version", version)
	}
	argv := []string{
		"docker", "run", "-i", "--rm", "--init", "--name", name,
		"--user", "65534:65534",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--tmpfs", "/home:rw,noexec,nosuid,nodev,size=64m",
		"--tmpfs", "/tmp:rw,exec,nosuid,nodev,size=512m",
		"--pids-limit", "256",
		"--memory", "1g",
	}
	for _, kv := range Env(u) {
		argv = append(argv, "-e", kv)
	}
	argv = append(argv, "-e", "HOME=/home")
	switch u.Registry {
	case sinkcatalog.RegistryNPM:
		argv = append(argv, "-e", "npm_config_cache=/tmp/npm", "-e", "npm_config_update_notifier=false",
			nodeImage, "npx", "--yes", "--package="+u.Package+"@"+version, "--", u.Command)
	case sinkcatalog.RegistryPyPI:
		argv = append(argv, "-e", "PIP_NO_INPUT=1",
			pythonImage, "sh", "-c", pypiScript, "sh", u.Package+"=="+version, u.Command)
	default:
		return nil, fmt.Errorf("registry %q", u.Registry)
	}
	return argv, nil
}

// Env is the environment of an entry's server, in a fixed order.
func Env(u sinkcatalog.Upstream) []string {
	out := make([]string, 0, len(u.Env))
	for _, k := range sortedKeys(u.Env) {
		out = append(out, k+"="+u.Env[k])
	}
	return out
}
