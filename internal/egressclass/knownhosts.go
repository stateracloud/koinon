// SPDX-License-Identifier: Apache-2.0

package egressclass

import (
	_ "embed"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"
	"sigs.k8s.io/yaml"

	"github.com/stateracloud/koinon/internal/agentenv"
)

// HostKind is the kind of a known host (ADR 0139 decision 7).
type HostKind string

// Host kinds.
const (
	HostRegistry      HostKind = "registry"
	HostToolchain     HostKind = "toolchain"
	HostCodeHost      HostKind = "code_host"
	HostDocumentation HostKind = "documentation"
)

// KnownHost is one entry of the known-host list.
type KnownHost struct {
	Host string   `json:"host"`
	Kind HostKind `json:"kind"`
	// Source says where the host was read: the file of the tool that uses it, at a version, or the observed
	// answer of the service.
	Source string `json:"source"`
}

//go:embed knownhosts.yaml
var knownHostsYAML []byte

// sharedBucketHosts are exact names where anybody can make a bucket under a path. They are not public
// suffixes, so the list of public suffixes does not refuse them.
var sharedBucketHosts = []string{"storage.googleapis.com", "storage.cloud.google.com", "firebasestorage.googleapis.com"}

// DefaultKnownHosts is the known-host list in the repository. It panics if the data breaks a rule: the
// specs check the data, so a build with a bad entry does not pass.
func DefaultKnownHosts() []KnownHost {
	hosts, err := parseKnownHosts(knownHostsYAML)
	if err != nil {
		panic(err)
	}
	return hosts
}

func parseKnownHosts(raw []byte) ([]KnownHost, error) {
	var doc struct {
		Hosts []KnownHost `json:"hosts"`
	}
	if err := yaml.UnmarshalStrict(raw, &doc); err != nil {
		return nil, fmt.Errorf("the known-host list: %w", err)
	}
	seen := map[string]bool{}
	for _, h := range doc.Hosts {
		if err := CheckKnownHost(h.Host); err != nil {
			return nil, err
		}
		if !slices.Contains([]HostKind{HostRegistry, HostToolchain, HostCodeHost, HostDocumentation}, h.Kind) {
			return nil, fmt.Errorf("the known host %q has an unknown kind %q", h.Host, h.Kind)
		}
		if strings.TrimSpace(h.Source) == "" {
			return nil, fmt.Errorf("the known host %q has no source", h.Host)
		}
		if seen[h.Host] {
			return nil, fmt.Errorf("the known host %q is in the list twice", h.Host)
		}
		seen[h.Host] = true
	}
	return doc.Hosts, nil
}

// CheckKnownHost refuses a host that the known-host list may not name: a wildcard or another pattern, a
// private name, a public suffix, and a name where anybody can make a bucket or a page. The same rules hold
// for the hosts that a platform admin adds.
func CheckKnownHost(h string) error {
	switch {
	case h == "" || h != strings.ToLower(h):
		return fmt.Errorf("the known host %q is not a lowercase host name", h)
	case strings.Contains(h, "*"):
		return fmt.Errorf("the known host %q is a wildcard: each entry is an exact name", h)
	case !agentenv.ValidExactHost(h):
		return fmt.Errorf("the known host %q is not a valid host name", h)
	case agentenv.PrivateName(h):
		return fmt.Errorf("the known host %q is a private name or an address", h)
	case agentenv.MultiTenantName(h) || slices.Contains(sharedBucketHosts, h):
		return fmt.Errorf("the known host %q is on a cloud domain where anybody can make a bucket or a page", h)
	}
	if s, _ := publicsuffix.PublicSuffix(h); s == h {
		return fmt.Errorf("the known host %q is a public suffix: its names belong to many owners", h)
	}
	if p := "koinon-probe." + h; publicSuffixOf(p) == p {
		return fmt.Errorf("the known host %q is under a wildcard rule of the public suffix list", h)
	}
	return nil
}

func publicSuffixOf(h string) string {
	s, _ := publicsuffix.PublicSuffix(h)
	return s
}

// KnownHosts is the known-host list in effect: the hosts of replace when it is not empty, else the default
// list and the hosts of add. Each host of add and replace must pass CheckKnownHost. The result is sorted and
// has no duplicates. A host that a platform admin gave has the source "platform admin".
func KnownHosts(add, replace []string) ([]KnownHost, error) {
	var out []KnownHost
	admin := func(hs []string) error {
		for _, h := range hs {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			if err := CheckKnownHost(h); err != nil {
				return err
			}
			out = append(out, KnownHost{Host: h, Source: SourcePlatformAdmin})
		}
		return nil
	}
	if len(replace) > 0 {
		if err := admin(replace); err != nil {
			return nil, err
		}
	} else {
		out = DefaultKnownHosts()
		if err := admin(add); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(out, func(a, b KnownHost) int { return strings.Compare(a.Host, b.Host) })
	return slices.CompactFunc(out, func(a, b KnownHost) bool { return a.Host == b.Host }), nil
}

// SourcePlatformAdmin is the source of a known host that a platform admin added.
const SourcePlatformAdmin = "platform admin"
