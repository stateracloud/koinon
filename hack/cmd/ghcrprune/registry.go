// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Docker's media types, which image-spec does not define. BuildKit and ko push both forms.
const (
	dockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	helmChartLayer     = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	// The artifact manifest of the OCI 1.1 release candidates; some old referrers use it.
	ociArtifactManifest = "application/vnd.oci.artifact.manifest.v1+json"
)

var acceptManifests = strings.Join([]string{
	ocispec.MediaTypeImageIndex, ocispec.MediaTypeImageManifest, dockerManifestList, dockerManifest, ociArtifactManifest,
}, ", ")

// Registry reads manifests and blobs over the OCI distribution API (ghcr.io). It answers a
// Bearer challenge with a token from the realm, with basic auth when it has a token of its own.
type Registry struct {
	Base   string // https://ghcr.io
	User   string
	Token  string
	Client *http.Client

	mu     sync.Mutex
	tokens map[string]string // scope -> bearer token
}

// errNotFound is a 404 from the registry: a listed version whose manifest is gone. It stops
// the run like any other read error.
var errNotFound = errors.New("not found in the registry")

// Manifest reads one manifest and returns the digests it names: the children of an index, and its
// subject when it is a referrer.
func (r *Registry) Manifest(ctx context.Context, repo, digest string) (Manifest, error) {
	m, err := r.manifest(ctx, repo, digest)
	if err != nil {
		return Manifest{}, err
	}
	var out Manifest
	for _, c := range m.Manifests {
		out.Children = append(out.Children, c.Digest.String())
	}
	if m.Subject != nil {
		out.Subject = m.Subject.Digest.String()
	}
	return out, nil
}

// rawManifest holds the fields of an index and of an image manifest in one struct: a digest
// can be either, and the media type field is optional in both.
type rawManifest struct {
	MediaType string               `json:"mediaType"`
	Manifests []ocispec.Descriptor `json:"manifests"`
	Layers    []ocispec.Descriptor `json:"layers"`
	Subject   *ocispec.Descriptor  `json:"subject"`
}

func (r *Registry) manifest(ctx context.Context, repo, digest string) (rawManifest, error) {
	body, err := r.get(ctx, repo, "/manifests/"+digest, acceptManifests)
	if err != nil {
		return rawManifest{}, err
	}
	var m rawManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return rawManifest{}, fmt.Errorf("manifest %s@%s: %w", repo, digest, err)
	}
	return m, nil
}

var digestRE = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// ChartPins reads a chart's content layer and returns every sha256 digest that a file of the
// chart names. The chart's values pin the sandbox images by digest; reading every file also
// catches a pin outside values.yaml.
func (r *Registry) ChartPins(ctx context.Context, repo, digest string) ([]string, error) {
	m, err := r.manifest(ctx, repo, digest)
	if err != nil {
		return nil, err
	}
	var pins []string
	layers := 0
	for _, l := range m.Layers {
		if l.MediaType != helmChartLayer {
			continue
		}
		blob, err := r.get(ctx, repo, "/blobs/"+l.Digest.String(), "*/*")
		if err != nil {
			return nil, err
		}
		found, err := tarDigests(blob)
		if err != nil {
			return nil, fmt.Errorf("chart %s@%s: %w", repo, digest, err)
		}
		pins = append(pins, found...)
		layers++
	}
	if layers == 0 {
		return nil, fmt.Errorf("chart %s@%s: no helm chart content layer", repo, digest)
	}
	return pins, nil
}

// tarDigests returns the sha256 digests in the files of a gzipped tar.
func tarDigests(blob []byte) ([]string, error) {
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	var out []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 8<<20))
		if err != nil {
			return nil, err
		}
		out = append(out, digestRE.FindAllString(string(data), -1)...)
	}
}

func (r *Registry) get(ctx context.Context, repo, path, accept string) ([]byte, error) {
	u := strings.TrimSuffix(r.Base, "/") + "/v2/" + repo + path
	scope := "repository:" + repo + ":pull"
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		r.mu.Lock()
		tok := r.tokens[scope]
		r.mu.Unlock()
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := r.Client.Do(req) // #nosec G704 -- the registry base is a flag; the default is ghcr.io
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			return body, nil
		case resp.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("GET %s: %w", u, errNotFound)
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			tok, err := r.token(ctx, resp.Header.Get("WWW-Authenticate"), scope)
			if err != nil {
				return nil, fmt.Errorf("GET %s: %w", u, err)
			}
			r.mu.Lock()
			if r.tokens == nil {
				r.tokens = map[string]string{}
			}
			r.tokens[scope] = tok
			r.mu.Unlock()
		default:
			return nil, fmt.Errorf("GET %s: HTTP %d: %s", u, resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
}

var challengeRE = regexp.MustCompile(`(\w+)="([^"]*)"`)

// token answers a `Bearer realm="...",service="..."` challenge with a pull token for scope.
func (r *Registry) token(ctx context.Context, challenge, scope string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("unsupported auth challenge %q", challenge)
	}
	params := map[string]string{}
	for _, m := range challengeRE.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	if params["realm"] == "" {
		return "", fmt.Errorf("auth challenge %q has no realm", challenge)
	}
	q := url.Values{"scope": {scope}}
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	if r.Token != "" {
		// The token goes only to a realm on the registry's own scheme and host.
		base, err1 := url.Parse(r.Base)
		realm, err2 := url.Parse(params["realm"])
		if err1 != nil || err2 != nil || base.Host != realm.Host || base.Scheme != realm.Scheme {
			return "", fmt.Errorf("auth realm %q is not on the registry host; the token is not sent", params["realm"])
		}
		req.SetBasicAuth(r.User, r.Token)
	}
	resp, err := r.Client.Do(req) // #nosec G704 -- the realm comes from the registry's own challenge
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token from %s: HTTP %d", params["realm"], resp.StatusCode)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return "", err
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", fmt.Errorf("token from %s: empty", params["realm"])
	}
	return t.Token, nil
}
