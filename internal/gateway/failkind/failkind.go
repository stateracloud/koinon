// SPDX-License-Identifier: Apache-2.0

// Package failkind gives the failure of an upstream exchange of koinon-gateway one kind from a fixed set
// (issue #1840). The model path and the MCP path use the kind in a metric label, an audit row and a log line,
// so the set is fixed (ADR 0023) and the kind never holds the text of the error: that text can hold a URL
// with a token, a header or a part of a body.
package failkind

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strconv"
	"syscall"

	"github.com/stateracloud/koinon/internal/catalog"
)

// Kind is the class of a failed upstream exchange.
type Kind string

// The kinds. Of gives one of them; the MCP path adds TooLarge and JSONRPC from its own errors.
const (
	// Connect: the connection to the upstream failed: it was refused, or the dial failed.
	Connect Kind = "connect"
	// ConnectTimeout: the dial of the upstream did not end in time. The gateway never reached the upstream.
	ConnectTimeout Kind = "connect_timeout"
	// DNS: the lookup of the upstream's name failed.
	DNS Kind = "dns"
	// TLS: the TLS handshake failed, or the gateway could not verify the upstream's certificate.
	TLS Kind = "tls"
	// Policy: the URL policy of the gateway refused the upstream's host or address.
	Policy Kind = "policy"
	// Timeout: the exchange did not end in time, after the connection.
	Timeout Kind = "timeout"
	// Reset: the upstream closed or reset the connection after the connect, before its answer was complete.
	Reset Kind = "reset"
	// HTTP4xx and HTTP5xx: the upstream answered with an HTTP status of 400 to 499, or of 500 or more.
	HTTP4xx Kind = "http_4xx"
	HTTP5xx Kind = "http_5xx"
	// TooLarge: the upstream's answer was larger than the gateway allows.
	TooLarge Kind = "too_large"
	// JSONRPC: the upstream answered with a JSON-RPC error.
	JSONRPC Kind = "jsonrpc"
	// Canceled: the caller ended the exchange.
	Canceled Kind = "canceled"
	// Other: a failure that no kind above names.
	Other Kind = "error"
)

// Kinds is every kind, so each series of a metric exists from the start.
func Kinds() []Kind {
	return []Kind{Connect, ConnectTimeout, DNS, TLS, Policy, Timeout, Reset, HTTP4xx, HTTP5xx, TooLarge, JSONRPC, Canceled, Other}
}

// StatusError is an HTTP answer that the gateway takes as a failure. Its text holds only the status.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	return "the upstream answered with HTTP status " + strconv.Itoa(e.Code)
}

// Of gives the kind of err, from typed checks on its chain only. nil gives "".
func Of(err error) Kind {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return Canceled
	}
	var se *StatusError
	if errors.As(err, &se) {
		if se.Code >= 500 {
			return HTTP5xx
		}
		return HTTP4xx
	}
	var de *catalog.DialError
	if errors.As(err, &de) {
		switch de.Failure {
		case catalog.DialPolicy:
			return Policy
		case catalog.DialLookup, catalog.DialLookupTemporary:
			return DNS
		case catalog.DialCanceled:
			return Canceled
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return DNS
	}
	if isTLS(err) {
		return TLS
	}
	var (
		oe *net.OpError
		ne net.Error
	)
	timedOut := errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
	if (de != nil && de.Failure == catalog.DialConnect) || (errors.As(err, &oe) && oe.Op == "dial") ||
		errors.Is(err, syscall.ECONNREFUSED) {
		if timedOut {
			return ConnectTimeout
		}
		return Connect
	}
	if timedOut {
		return Timeout
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return Reset
	}
	return Other
}

func isTLS(err error) bool {
	var (
		verify   *tls.CertificateVerificationError
		record   tls.RecordHeaderError
		alert    tls.AlertError
		unknown  x509.UnknownAuthorityError
		hostname x509.HostnameError
		invalid  x509.CertificateInvalidError
	)
	return errors.As(err, &verify) || errors.As(err, &record) || errors.As(err, &alert) ||
		errors.As(err, &unknown) || errors.As(err, &hostname) || errors.As(err, &invalid)
}
