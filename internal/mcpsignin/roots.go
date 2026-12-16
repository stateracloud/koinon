// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
)

// TLSConfig is the TLS of the calls to authorization servers (discovery, token, registration and revocation): the
// system roots, and the PEM bundle in caFile added to them (the chart value api.mcpSignIn.caBundle; issue #1805).
// An empty caFile is nil: the system roots only. A file that holds no PEM certificate is an error, so a wrong bundle
// stops the start and is not found at the first sign-in.
func TLSConfig(caFile string) (*tls.Config, error) {
	if caFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(caFile) //nolint:gosec // an operator's flag
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s holds no PEM certificate", caFile)
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}
