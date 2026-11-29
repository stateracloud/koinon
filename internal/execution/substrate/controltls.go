// SPDX-License-Identifier: Apache-2.0

package substrate

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"

	"google.golang.org/grpc/credentials"
)

// controlCreds are the TLS credentials of the ateapi connection when a CA file is set. ateapi's certificate comes
// from Substrate's servicedns signer, and the chart mounts that signer's ClusterTrustBundle as the CA file
// (issue #1551). The kubelet rewrites that file when the signer rotates its roots, so every handshake builds its
// tls.Config from the current file, as the router connection does (routerCreds): a root rotation needs no restart and
// no verification is skipped.
type controlCreds struct {
	serverName string // empty: the authority of the channel
	ca         *roots

	mu sync.RWMutex // guards serverName
}

// controlCredentials reads the CA file once, so that a missing or malformed file fails at dial time.
func controlCredentials(serverName, caFile string) (credentials.TransportCredentials, error) {
	ca := &roots{file: &watchedFile{path: caFile}, what: "CA"}
	if _, err := ca.get(); err != nil {
		return nil, err
	}
	return &controlCreds{serverName: serverName, ca: ca}, nil
}

func (c *controlCreds) ClientHandshake(ctx context.Context, authority string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	pool, err := c.ca.get()
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	c.mu.RLock()
	name := c.serverName
	c.mu.RUnlock()
	// A set name replaces the authority of the channel. grpc's TLS credentials (v1.85 credentials/tls.go
	// ClientHandshake) set tls.Config.ServerName from the name they are given, without its port: the authority
	// "api.ate-system.svc:443" checks "api.ate-system.svc", as the plain TLS credentials of a connection without a CA
	// file do. Pass that name, never a tls.Config.ServerName that carries a port.
	if name == "" {
		name = authority
	}
	return credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}).ClientHandshake(ctx, name, conn)
}

func (c *controlCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	_ = conn.Close()
	return nil, nil, errors.New("substrate: the control credentials are client side only")
}

// Info names the set server name, so that grpc uses it as the authority of the channel (the :authority header), as
// grpc's own TLS credentials do.
func (c *controlCreds) Info() credentials.ProtocolInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return credentials.ProtocolInfo{SecurityProtocol: "tls", SecurityVersion: "1.2", ServerName: c.serverName}
}

func (c *controlCreds) Clone() credentials.TransportCredentials {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return &controlCreds{serverName: c.serverName, ca: c.ca}
}

func (c *controlCreds) OverrideServerName(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.serverName = name
	return nil
}
