// SPDX-License-Identifier: Apache-2.0

package codehost

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stateracloud/koinon/connectors"
)

// MaxCABundleBytes bounds a connection's CA bundle.
const MaxCABundleBytes = 256 << 10

// Site is where a connection's code host lives (ADR 0062): a base URL and an optional CA
// bundle, stored in the non-secret config of the connection under baseUrl and caBundle. Both
// are empty for a connection on the connector's default host. A CA bundle is public, so it is
// stored and delivered like any other config.
type Site struct {
	// BaseURL is the host's web base URL, https://host[:port].
	BaseURL string `json:"baseUrl,omitempty"`
	// CABundle is PEM certificates that sign the host's TLS certificate, besides the system
	// roots.
	CABundle string `json:"caBundle,omitempty"`
	// CIDirs are directories, besides the provider's CI paths, that run CI on this connection's
	// host (a Gitea server's WORKFLOW_DIRS); the workflow guard refuses them (ADR 0062). Stored
	// cleaned, relative to the repository root.
	CIDirs []string `json:"ciDirs,omitempty"`
}

// SiteOf decodes the site of a connection's config.
func SiteOf(config []byte) (Site, error) {
	var s Site
	if len(config) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(config, &s); err != nil {
		return Site{}, fmt.Errorf("codehost: decode connection config: %w", err)
	}
	return s, nil
}

// Location resolves the base URL against the connector type.
func (s Site) Location(t *connectors.Type) (connectors.Location, error) {
	return t.Locate(s.BaseURL)
}

// Pool returns the system roots plus the connection's CA bundle; nil when there is no bundle
// (use the transport's defaults).
func (s Site) Pool() (*x509.CertPool, error) {
	if strings.TrimSpace(s.CABundle) == "" {
		return nil, nil
	}
	return CertPool(s.CABundle)
}

// CertPool parses a PEM bundle into the system roots plus its certificates. It fails when
// ParseCABundle refuses the bundle.
func CertPool(bundle string) (*x509.CertPool, error) {
	certs, err := ParseCABundle(bundle)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	for _, c := range certs {
		pool.AddCert(c)
	}
	return pool, nil
}

// ValidateCABundle is the check a record applies when it stores a bundle: ParseCABundle without its
// certificates.
func ValidateCABundle(bundle string) error {
	_, err := ParseCABundle(bundle)
	return err
}

// ParseCABundle is the one parse of a CA bundle (issue #1786): koinon-api applies it when it stores a
// bundle, the reconciler before it puts a connection's bundle on the egress routes, and koinon-gateway
// before it verifies a route with it. The bundle is at most MaxCABundleBytes, holds CERTIFICATE blocks
// only (a private key pasted by mistake is refused: the bundle is stored as public config and copied into
// sandboxes), at least one, and each block parses as an X.509 certificate. The error never quotes the
// bundle.
func ParseCABundle(bundle string) ([]*x509.Certificate, error) {
	if len(bundle) > MaxCABundleBytes {
		return nil, fmt.Errorf("the CA bundle is larger than %d KiB", MaxCABundleBytes>>10)
	}
	var certs []*x509.Certificate
	rest := []byte(bundle)
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("the CA bundle holds a %q block; only CERTIFICATE blocks are allowed", block.Type)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("the CA bundle's certificate %d does not parse: %w", len(certs)+1, err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, errors.New("the CA bundle holds no PEM certificate")
	}
	return certs, nil
}

// CapabilitiesOf builds the capability descriptor of a code-host connector type from its data.
func CapabilitiesOf(t *connectors.Type) (Capabilities, error) {
	c := t.Spec.Capabilities
	if c == nil {
		return Capabilities{}, fmt.Errorf("codehost: the %s connector type has no capability descriptor", t.Metadata.ID)
	}
	out := Capabilities{
		DisplayName:         c.DisplayName,
		CredentialClass:     c.CredentialClass,
		NarrowsRepositories: c.NarrowsRepositories,
		NarrowsPermissions:  c.NarrowsPermissions,
		MaxRepositories:     c.MaxRepositories,
		CanDenyCI:           c.CanDenyCI,
		ExactModes:          c.ExactModes,
		Writes:              c.Writes,
		CIPaths:             append([]string(nil), t.Spec.CIPaths...),
		CIPathsFoldCase:     t.Spec.CIPathsFoldCase,
	}
	if l := t.Spec.Auth.TokenLifetime; l != "" {
		d, err := time.ParseDuration(l)
		if err != nil {
			return Capabilities{}, fmt.Errorf("codehost: %s token lifetime: %w", t.Metadata.ID, err)
		}
		out.TokenLifetime = d
	}
	if w := t.Spec.Auth.TokenWarnAfter; w != "" {
		d, err := time.ParseDuration(w)
		if err != nil {
			return Capabilities{}, fmt.Errorf("codehost: %s token warning age: %w", t.Metadata.ID, err)
		}
		out.TokenWarnAfter = d
	}
	return out, nil
}
