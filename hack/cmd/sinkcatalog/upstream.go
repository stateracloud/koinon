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

	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

// Release is the newest release of an entry's package, as its registry gives it.
type Release struct {
	Version string
	// Digest is the npm integrity (sha512-...) or the sha256 of the PyPI wheel (sha256:...), "-" when the
	// registry gives none.
	Digest string
}

// Registries are the base URLs of the registries; a test points them at a fake.
type Registries struct {
	NPM  string
	PyPI string
}

var defaultRegistries = Registries{NPM: "https://registry.npmjs.org", PyPI: "https://pypi.org"}

var (
	releaseVersionRE = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){1,3}([.+-]?[A-Za-z0-9]{1,32}(\.[A-Za-z0-9]{1,32}){0,3})?$`)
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
	if !releaseVersionRE.MatchString(r.Version) {
		return Release{}, fmt.Errorf("%s %s: the newest version %q does not look like a release version", u.Registry, u.Package, r.Version)
	}
	if r.Digest == "" || !digestRE.MatchString(r.Digest) {
		r.Digest = "-"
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

// Command is the command line that runs exactly version of an entry's package over stdio: npx for npm, pipx for
// PyPI (both on the GitHub runner images).
func Command(u sinkcatalog.Upstream, version string) ([]string, error) {
	if !releaseVersionRE.MatchString(version) {
		return nil, fmt.Errorf("version %q does not look like a release version", version)
	}
	switch u.Registry {
	case sinkcatalog.RegistryNPM:
		return []string{"npx", "--yes", "--package=" + u.Package + "@" + version, "--", u.Command}, nil
	case sinkcatalog.RegistryPyPI:
		return []string{"pipx", "run", "--no-cache", "--spec", u.Package + "==" + version, u.Command}, nil
	}
	return nil, fmt.Errorf("registry %q", u.Registry)
}

// Env is the environment of an entry's server, in a fixed order.
func Env(u sinkcatalog.Upstream) []string {
	out := make([]string, 0, len(u.Env))
	for _, k := range sortedKeys(u.Env) {
		out = append(out, k+"="+u.Env[k])
	}
	return out
}
