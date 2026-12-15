// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Container registries. The Bearer challenge is answered anonymously. Dating order (#537, ADR 0079):
//  1. org.opencontainers.image.created on the manifest (or index / descriptor annotations)
//  2. the image config's `created` field (normal container images)
//  3. the registry's publish time, when the registry exposes one
//
// A reference that cannot be dated fails; it is never skipped (except reserved test domains and the
// harness base images, which this repository builds itself).

const (
	manifestAccept = "application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json"
	headAccept     = "application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json,application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json"
)

var (
	reRealm   = regexp.MustCompile(`realm="([^"]+)"`)
	reService = regexp.MustCompile(`service="([^"]+)"`)
)

func lastGroup(re *regexp.Regexp, s string) string {
	all := re.FindAllStringSubmatch(s, -1)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1][1]
}

// registryGet reads a manifest or a blob. It asks without credentials first; on a refusal it reads the
// Bearer challenge of a HEAD request, asks the realm for an anonymous token and asks again with it.
func (c *checker) registryGet(host, repo, path, accept string) ([]byte, error) {
	u := "https://" + host + "/v2/" + repo + "/" + path
	h := http.Header{}
	if accept != "" {
		h.Set("Accept", accept)
	}
	if b, err := c.o.fetch.get(c.ctx, u, h); err == nil {
		return b, nil
	}
	hdr, err := c.o.fetch.head(c.ctx, u, h)
	if err != nil {
		return nil, err
	}
	www := hdr.Get("Www-Authenticate")
	if www == "" {
		return nil, errNoChallenge
	}
	var tok struct {
		Token       *string `json:"token"`
		AccessToken *string `json:"access_token"`
	}
	token := "null" // what jq prints for a document without either
	if c.getJSON(lastGroup(reRealm, www)+"?service="+lastGroup(reService, www)+"&scope=repository:"+repo+":pull", nil, &tok) {
		switch {
		case tok.Token != nil:
			token = *tok.Token
		case tok.AccessToken != nil:
			token = *tok.AccessToken
		}
	}
	h.Set("Authorization", "Bearer "+token)
	return c.o.fetch.get(c.ctx, u, h)
}

type constError string

func (e constError) Error() string { return string(e) }

const errNoChallenge = constError("no authentication challenge")

// registryPublished is a publish time the registry itself exposes: Docker Hub's tag API has last_updated; a
// HEAD Last-Modified on the manifest is used when present. The HTTP Date header is not a publish time and is
// ignored.
func (c *checker) registryPublished(host, repo, ref string) string {
	if host == "registry-1.docker.io" && !strings.HasPrefix(ref, "sha256:") {
		var doc struct {
			LastUpdated *string `json:"last_updated"`
		}
		if c.getJSON("https://hub.docker.com/v2/repositories/"+repo+"/tags/"+ref, nil, &doc) && doc.LastUpdated != nil && *doc.LastUpdated != "" {
			return *doc.LastUpdated
		}
	}
	hdr, err := c.o.fetch.head(c.ctx, "https://"+host+"/v2/"+repo+"/manifests/"+ref, http.Header{"Accept": {headAccept}})
	if err != nil {
		return ""
	}
	lm := hdr.Get("Last-Modified")
	if lm == "" {
		return ""
	}
	t, err := http.ParseTime(lm)
	if err != nil {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// reservedTestDomain is an RFC 2606 or RFC 6761 name: a test fixture, never something a build pulls.
func reservedTestDomain(host string) bool {
	h, _, _ := strings.Cut(host, ":")
	switch h {
	case "example.com", "example.net", "example.org":
		return true
	}
	for _, suf := range []string{".example.com", ".example.net", ".example.org", ".example", ".test", ".invalid", ".localhost"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

func cut70(s string) string {
	if len(s) > 70 {
		return s[:70]
	}
	return s
}

// newest keeps the newest ISO time seen (a text comparison, as the bash form does).
type newest struct{ t string }

func (n *newest) consider(created string) {
	if created == "" || created == "null" {
		return
	}
	if n.t == "" || created > n.t {
		n.t = created
	}
}

func isJSON(b []byte) bool {
	var v any
	return json.Unmarshal(b, &v) == nil && v != nil && v != false
}

// checkImage dates `name[:tag]@sha256:digest` or `name:tag` by the registry.
func (c *checker) checkImage(ref string) {
	ref = strings.TrimPrefix(ref, "oci://")
	name, digest, _ := strings.Cut(ref, "@")
	tag := ""
	if last := name[strings.LastIndex(name, "/")+1:]; strings.Contains(last, ":") {
		i := strings.LastIndex(name, ":")
		tag, name = name[i+1:], name[:i]
	}
	host, repo := imageLocation(name)
	if reservedTestDomain(host) {
		c.printf("SKIP    image %s (reserved test domain)\n", cut70(ref))
		return
	}
	// The harness base images are this repository's own build (#1578). Their inputs are checked on their own:
	// the Ubuntu base image above, and the snapshot id, which is a date. Their timestamps are the snapshot date.
	if name == "ghcr.io/stateracloud/koinon/harness-base" || name == "ghcr.io/stateracloud/koinon/harness-base-fetch" {
		c.printf("SKIP    image %s (own build, inputs are checked)\n", cut70(ref))
		return
	}
	rest := digest
	if rest == "" {
		rest = tag
	}
	if rest == "" {
		rest = "latest"
	}
	idx, err := c.registryGet(host, repo, "manifests/"+rest, manifestAccept)
	if err != nil || !isJSON(idx) {
		c.report("image "+ref, ageVal{}, host+": manifest not readable anonymously", "")
		return
	}
	var n newest
	src := ""
	annotated := func(doc []byte) {
		for _, created := range ociAnnotationCreated(doc) {
			n.consider(created)
			src = "annotation"
		}
	}
	annotated(idx)
	var configs []string
	var index struct {
		Manifests *[]struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS string `json:"os"`
			} `json:"platform"`
		} `json:"manifests"`
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	_ = json.Unmarshal(idx, &index)
	if index.Manifests != nil {
		// Only the linux images count: the attestation manifests have the platform "unknown".
		for _, d := range *index.Manifests {
			if d.Platform.OS != "linux" || d.Digest == "" {
				continue
			}
			m, err := c.registryGet(host, repo, "manifests/"+d.Digest, manifestAccept)
			if err != nil || !isJSON(m) {
				continue
			}
			annotated(m)
			var one struct {
				Config struct {
					Digest string `json:"digest"`
				} `json:"config"`
			}
			if json.Unmarshal(m, &one) == nil && one.Config.Digest != "" {
				configs = append(configs, one.Config.Digest)
			}
		}
	} else if index.Config.Digest != "" {
		configs = append(configs, index.Config.Digest)
	}
	// 2. Image config `created` (normal container images; Helm configs have none).
	if n.t == "" {
		for _, cfg := range configs {
			b, err := c.registryGet(host, repo, "blobs/"+cfg, "")
			if err != nil {
				continue
			}
			var doc struct {
				Created *string `json:"created"`
			}
			if json.Unmarshal(b, &doc) == nil && doc.Created != nil && *doc.Created != "" {
				n.consider(*doc.Created)
				src = "config"
			}
		}
	}
	// 3. Registry publish time when the registry exposes one.
	if n.t == "" {
		if created := c.registryPublished(host, repo, rest); created != "" {
			n.consider(created)
			src = "registry"
		}
	}
	if n.t == "" {
		c.report("image "+ref, ageVal{}, host+": no created annotation, image config time or registry publish time", "")
		return
	}
	c.report("image "+cut70(ref), c.ageOf(n.t), host+" "+src+" "+n.t, "")
}

// checkChartDep dates a chart dependency: OCI repositories are read like images, HTTP repositories from
// their index.yaml.
func (c *checker) checkChartDep(name, ver, repo string) {
	if strings.HasPrefix(repo, "oci://") {
		c.checkImage(strings.TrimPrefix(repo, "oci://") + "/" + name + ":" + ver)
		return
	}
	t := ""
	if b, err := c.o.fetch.get(c.ctx, strings.TrimRight(repo, "/")+"/index.yaml", nil); err == nil {
		var doc struct {
			Entries map[string][]struct {
				Version string  `yaml:"version"`
				Created *string `yaml:"created"`
			} `yaml:"entries"`
		}
		if yaml.Unmarshal(b, &doc) == nil {
			for _, e := range doc.Entries[name] {
				if e.Version == ver {
					t = "null" // yq prints null for an entry without the field
					if e.Created != nil {
						t = *e.Created
					}
					break
				}
			}
		}
	}
	a := ageVal{}
	if t != "" && t != "null" {
		a = c.ageOf(t)
	}
	c.report("chart "+name+" "+ver, a, repo+" index.yaml "+orNoAnswer(t), "")
}
