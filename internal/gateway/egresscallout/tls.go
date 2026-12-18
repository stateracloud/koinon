// SPDX-License-Identifier: Apache-2.0

package egresscallout

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
)

// The callout serves mTLS only (ADR 0139 decision 5). Substrate v1.1.0 connects to it from atenet-egress
// (cmd/ate-setup/internal/steps/overlay.go, emitAdditionalEgressExtprocCluster): TLS 1.3, the SNI
// "<service>.<namespace>.svc", a server certificate that the servicedns signer's ClusterTrustBundle verifies with that
// DNS name, and the client certificate of atenet-egress from the podidentity signer
// (spiffe://cluster.local/ns/<substrate namespace>/sa/atenet-egress).
//
// So the pod gets two projected files: a podCertificate of the servicedns signer (its serving certificate, the
// signer puts the DNS names of the Services that select the pod in it) and the ClusterTrustBundle of the podidentity
// signer (the CA of the client). The kubelet rotates both in place, so they are read again when they change.

// TLSFiles names the files of the TLS listener and the clients that it admits.
type TLSFiles struct {
	// CredentialBundle is one PEM file with the private key and the certificate chain of the server (the
	// credential-bundle.pem of a podCertificate projection).
	CredentialBundle string
	// ClientCA is the PEM bundle that verifies the client certificates (the podidentity ClusterTrustBundle).
	ClientCA string
	// ClientIDs are the SPIFFE IDs that a client certificate may carry: atenet-egress only. Required.
	ClientIDs []string
}

// Client refusal reasons (a fixed set, for the metric).
const (
	refuseNoCert      = "no_certificate"
	refuseUntrusted   = "untrusted"
	refuseNotAllowed  = "not_allowed"
	refuseUnavailable = "unavailable"
)

var clientRefusals = []string{refuseNoCert, refuseUntrusted, refuseNotAllowed, refuseUnavailable}

// ErrClientNotAllowed is the handshake error for a client that is not atenet-egress.
var ErrClientNotAllowed = errors.New("egresscallout: the client is not atenet-egress")

// ServerTLS returns the TLS configuration of the listener. It reads both files once, so a missing file fails at start.
func (s *Server) ServerTLS(f TLSFiles) (*tls.Config, error) {
	if f.CredentialBundle == "" || f.ClientCA == "" {
		return nil, errors.New("egresscallout: the TLS listener needs the credential bundle and the client CA")
	}
	if len(f.ClientIDs) == 0 {
		return nil, errors.New("egresscallout: the TLS listener needs the SPIFFE ID of atenet-egress")
	}
	cert := &watchedFile{path: f.CredentialBundle}
	ca := &watchedFile{path: f.ClientCA}
	k := &keyPair{file: cert, reload: s.reloadWatch(fileServerCert)}
	roots := &caPool{file: ca, reload: s.reloadWatch(fileClientCA)}
	if _, err := k.get(); err != nil {
		return nil, err
	}
	if _, err := roots.get(); err != nil {
		return nil, err
	}
	ids := slices.Clone(f.ClientIDs)
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The chain is checked in VerifyConnection against the CA as it is now, so a CA rotation needs no restart.
		ClientAuth: tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return k.get()
		},
		NextProtos: []string{"h2"},
		VerifyConnection: func(cs tls.ConnectionState) error {
			reason, err := verifyClient(cs, roots, ids)
			if err != nil {
				s.m.refusedTLS.WithLabelValues(reason).Inc()
			}
			return err
		},
	}, nil
}

// verifyClient checks the client chain against the CA and the SPIFFE ID against ids. It returns the refusal reason
// with the error.
func verifyClient(cs tls.ConnectionState, roots *caPool, ids []string) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return refuseNoCert, errors.New("egresscallout: no client certificate")
	}
	pool, err := roots.get()
	if err != nil {
		return refuseUnavailable, err
	}
	leaf := cs.PeerCertificates[0]
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return refuseUntrusted, fmt.Errorf("egresscallout: the client certificate does not verify: %w", err)
	}
	// One URI SAN, and it is an allowed ID. A certificate with more URIs is refused: no ID is chosen.
	if len(leaf.URIs) != 1 || !slices.Contains(ids, leaf.URIs[0].String()) {
		return refuseNotAllowed, ErrClientNotAllowed
	}
	return "", nil
}

// watchedFile is a file that is read again when it changes on disk. The kubelet replaces a projected file by
// switching a symbolic link, so a changed file has another inode, time or size.
type watchedFile struct {
	path string

	mu   sync.Mutex
	info os.FileInfo
	data []byte
}

// read returns the current content and whether it changed since the last read.
func (w *watchedFile) read() ([]byte, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fi, err := os.Stat(w.path)
	if err != nil {
		return nil, false, err
	}
	if w.info != nil && os.SameFile(w.info, fi) && w.info.ModTime().Equal(fi.ModTime()) && w.info.Size() == fi.Size() {
		return w.data, false, nil
	}
	b, err := os.ReadFile(w.path)
	if err != nil {
		return nil, false, err
	}
	changed := !bytes.Equal(b, w.data)
	w.info, w.data = fi, b
	return b, changed, nil
}

// keyPair is the server certificate of a credential bundle.
type keyPair struct {
	file   *watchedFile
	reload *reloadWatch
	mu     sync.Mutex
	cert   *tls.Certificate
	// good is whether the bytes last read from the file loaded.
	good bool
}

func (k *keyPair) get() (*tls.Certificate, error) {
	// The lock covers the read too, so two handshakes see the file's versions in the order they were read.
	k.mu.Lock()
	defer k.mu.Unlock()
	b, changed, err := k.file.read()
	if err != nil {
		err = fmt.Errorf("egresscallout: read the credential bundle: %w", err)
		if k.cert != nil {
			k.reload.failed(err) // a file that is replaced for a moment: keep the last good certificate
			return k.cert, nil
		}
		return nil, err
	}
	if !changed && k.cert != nil {
		if k.good {
			k.reload.loaded() // the file is back as it was after a read error
		}
		return k.cert, nil
	}
	c, err := tls.X509KeyPair(b, b)
	if err != nil {
		err = fmt.Errorf("egresscallout: the credential bundle holds no key pair: %w", err)
		k.good = false
		if k.cert != nil {
			k.reload.failed(err)
			return k.cert, nil
		}
		return nil, err
	}
	k.cert, k.good = &c, true
	k.reload.loaded()
	return k.cert, nil
}

// caPool is the client CA of a trust bundle.
type caPool struct {
	file   *watchedFile
	reload *reloadWatch
	mu     sync.Mutex
	pool   *x509.CertPool
	// good is whether the bytes last read from the file loaded.
	good bool
}

func (p *caPool) get() (*x509.CertPool, error) {
	// The lock covers the read too, so two handshakes see the file's versions in the order they were read.
	p.mu.Lock()
	defer p.mu.Unlock()
	b, changed, err := p.file.read()
	if err != nil {
		err = fmt.Errorf("egresscallout: read the client CA: %w", err)
		if p.pool != nil {
			p.reload.failed(err)
			return p.pool, nil
		}
		return nil, err
	}
	if !changed && p.pool != nil {
		if p.good {
			p.reload.loaded() // the file is back as it was after a read error
		}
		return p.pool, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		err := errors.New("egresscallout: the client CA file holds no certificate")
		p.good = false
		if p.pool != nil {
			p.reload.failed(err)
			return p.pool, nil
		}
		return nil, err
	}
	p.pool, p.good = pool, true
	p.reload.loaded()
	return p.pool, nil
}

// The files of the listener, for the metric of failed reloads (a fixed set).
const (
	fileServerCert = "server_certificate"
	fileClientCA   = "client_ca"
)

var tlsFiles = []string{fileServerCert, fileClientCA}

// reloadWatch makes a failed reload of a TLS file visible. The listener keeps the last good certificate or CA, which
// is right while the kubelet replaces a file, but a rotation that fails for good would otherwise go unseen until the
// old certificate expires. Each failure counts; the log has one line when a file starts to fail and one when it loads
// again.
type reloadWatch struct {
	file    string
	log     *slog.Logger
	count   func()
	mu      sync.Mutex
	failing bool
}

func (s *Server) reloadWatch(file string) *reloadWatch {
	c := s.m.reloadFailures.WithLabelValues(file)
	return &reloadWatch{file: file, log: s.log, count: c.Inc}
}

func (r *reloadWatch) failed(err error) {
	r.count()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.failing {
		r.failing = true
		r.log.Warn("egress callout keeps the last good TLS file: the new one does not load", "file", r.file, "err", err)
	}
}

func (r *reloadWatch) loaded() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failing {
		r.failing = false
		r.log.Info("egress callout loaded the TLS file again", "file", r.file)
	}
}
