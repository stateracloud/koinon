// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpcredfile"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Credential kinds, as the span and the audit row name them. They are fixed values, never a token. The one list
// of kinds, and how the scrub covers each one, is [credkind] (#1221).
var (
	CredentialNone   = credkind.None
	CredentialStatic = credkind.MCPStatic
	// CredentialError is the kind of a call whose credential could not be read.
	CredentialError = credkind.Error
)

// Credential is what the gateway sends to one target for one agent. It exists only between the
// gateway and the target: an agent never sees it, and no span, log line or audit row carries Value.
type Credential struct {
	// Kind names the source: CredentialNone, CredentialStatic, and in later slices the MCP sign-in
	// token (ADR 0096) and the passport (ADR 0073). The scrub covers the value by the rule of its kind
	// ([credkind.Lookup]); a kind that is not in the list is scrubbed by value.
	Kind credkind.Kind
	// Header and Value are set on every request to the target. Both are empty for CredentialNone.
	Header string
	Value  string
	// RecipientKeyID is the ID of the gateway key that opened a sealed credential (ADR 0097 decision 12). It
	// is empty for a credential that no key opened (a test source, CredentialNone). It is a name, never key material.
	RecipientKeyID string
	// scrubAlso are other secret values of the same credential that the scrub records and that are never sent: the
	// refresh token of a sign-in (ADR 0096 A5.6).
	scrubAlso []string
	// signIn is the sign-in token of a CredentialSignIn, for the retry after a 401 (ADR 0096 A1.5).
	signIn SignInToken
}

// OpenError is the failure to read a sealed credential. The call is refused and nothing goes upstream. Reason
// is one of the fixed reasons of [gatewaykeys.Metrics]; KeyID is the key ID the envelope names, when it has
// one. The text carries no byte of the envelope or the credential.
type OpenError struct {
	Reason string
	KeyID  string
	Err    error
}

func (e *OpenError) Error() string {
	msg := fmt.Sprintf("mcpgateway: the sealed credential cannot be opened (%s)", e.Reason)
	switch {
	case errors.Is(e.Err, ErrNotSealed), errors.Is(e.Err, errV1Envelope):
		// Fixed texts: they name no byte of the file.
		msg += ": " + e.Err.Error()
	}
	return msg
}

// errV1Envelope is a v1 envelope (sealed to the KEK) in a credential file. The gateway holds no KEK; the move of
// ADR 0097 12.5 seals the value to the gateway key.
var errV1Envelope = fmt.Errorf("%w: the credential is envelope v1, which only the KEK opens; run \"koinon-api keys seal-mcp\" to seal it to the gateway key", secretstore.ErrUnsupportedFormat)

func (e *OpenError) Unwrap() error { return e.Err }

// ErrNotSealed means a credential file is not a sealed MCP credential (an mcpv2- file). The gateway reads no
// plaintext credential file (ADR 0097 12.5 step 3): a file an earlier release wrote in the clear is refused.
var ErrNotSealed = errors.New("the credential file is not sealed to the gateway key (an mcpv2- file); the gateway reads no plaintext credential")

// CredentialSource resolves the credential for a call. It runs on every upstream request, so a
// rotated Secret file or a refreshed token applies without a restart.
type CredentialSource interface {
	Credential(ctx context.Context, t gateway.MCPTarget, agent gateway.AgentRef) (Credential, error)
}

// StaticCredentials is the CredentialSource of ADR 0057 item 5: the header, prefix and file of the
// target.
//
// The file is named mcpv2-... and holds a v2 envelope (ADR 0097 decision 12): the gateway opens it with Keys.
// With no Keys, or with a key that does not fit, the read fails closed (an [*OpenError]). Any other file, the
// plaintext file of an earlier release or a v1 envelope, is refused the same way: the gateway has no plaintext
// reader (12.5 step 3).
type StaticCredentials struct {
	// Keys are the gateway's recipient keys. Nil means no sealed credential can be opened.
	Keys *secretstore.RecipientKeyring
	// OnOpenFailure counts a refused sealed credential by its fixed reason. It may be nil. It runs on every
	// refused read, and one call can read the credential more than once.
	OnOpenFailure func(reason string)
}

// Credential implements CredentialSource.
func (c StaticCredentials) Credential(_ context.Context, t gateway.MCPTarget, _ gateway.AgentRef) (Credential, error) {
	if t.CredentialHeader == "" || t.CredentialFile == "" {
		return Credential{Kind: CredentialNone}, nil
	}
	b, err := os.ReadFile(t.CredentialFile)
	if err != nil {
		// The error names the file, never its content.
		return Credential{}, err
	}
	defer clear(b)
	plain, keyID, err := c.open(filepath.Base(t.CredentialFile), b)
	if err != nil {
		var oe *OpenError
		if c.OnOpenFailure != nil && errors.As(err, &oe) {
			c.OnOpenFailure(oe.Reason)
		}
		return Credential{}, err
	}
	defer clear(plain)
	return Credential{
		Kind: CredentialStatic, Header: t.CredentialHeader,
		Value: t.CredentialPrefix + strings.TrimRight(string(plain), "\r\n"), RecipientKeyID: keyID,
	}, nil
}

// open decrypts the content of a v2 credential file. The binding comes from the file name, and the envelope
// is authenticated against it: a file copied to another server, org or column fails to open.
func (c StaticCredentials) open(base string, content []byte) (plain []byte, keyID string, err error) {
	if !mcpcredfile.IsSealed(base) {
		return nil, "", &OpenError{Reason: gatewaykeys.ReasonFormat, Err: ErrNotSealed}
	}
	if f, err := secretstore.EnvelopeFormat(content); err == nil && f == secretstore.FormatV1 {
		return nil, "", &OpenError{Reason: gatewaykeys.ReasonFormat, Err: errV1Envelope}
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(content, &env); err != nil || env.Format != secretstore.FormatV2 {
		return nil, "", &OpenError{Reason: gatewaykeys.ReasonFormat, Err: secretstore.ErrUnsupportedFormat}
	}
	// The key ID comes from the file, so it is checked before it reaches a log row: a bad one is dropped.
	if !secretstore.ValidRecipientKeyID(env.RecipientKeyID) {
		env.RecipientKeyID = ""
	}
	org, server, ok := mcpcredfile.ParseSealed(base)
	if !ok {
		return nil, env.RecipientKeyID, &OpenError{Reason: gatewaykeys.ReasonFormat, KeyID: env.RecipientKeyID, Err: secretstore.ErrUnsupportedFormat}
	}
	if c.Keys == nil {
		return nil, env.RecipientKeyID, &OpenError{Reason: gatewaykeys.ReasonUnknownKey, KeyID: env.RecipientKeyID, Err: secretstore.ErrUnknownRecipientKey}
	}
	plain, err = c.Keys.Open(mcpcredfile.Binding(org, server), env)
	if err != nil {
		reason := gatewaykeys.ReasonOpen
		switch {
		case errors.Is(err, secretstore.ErrUnknownRecipientKey):
			reason = gatewaykeys.ReasonUnknownKey
		case errors.Is(err, secretstore.ErrUnsupportedFormat):
			reason = gatewaykeys.ReasonFormat
		}
		return nil, env.RecipientKeyID, &OpenError{Reason: reason, KeyID: env.RecipientKeyID, Err: err}
	}
	return plain, env.RecipientKeyID, nil
}

// credentialTransport sets the credential on each upstream request. The SDK builds the request, so
// no header of the agent's request is ever on it.
//
// Koinon's own services also get gateway.AgentHeader, the agent the key check found (ADR 0097 decision
// 5, exit criterion 7): the platform targets (Org "") and the ask targets (the mcpask proxy of an org
// server's ask-tier tools, #1315). They trust it because only the gateway reaches them. An org's server
// never gets it: it trusts nothing of Koinon's and needs no agent ID (gateway.MCPTarget.TrustsAgentHeader).
type credentialTransport struct {
	base   http.RoundTripper
	target gateway.MCPTarget
	agent  gateway.AgentRef
	src    CredentialSource
}

func (t *credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cred, err := t.src.Credential(req.Context(), t.target, t.agent)
	if err != nil {
		return nil, err
	}
	// A RoundTripper must not change the SDK's request: every header goes on a clone.
	req = req.Clone(req.Context())
	if t.target.TrustsAgentHeader() {
		req.Header.Set(gateway.AgentHeader, t.agent.String())
	}
	if pass, ok := passportOf(req.Context()); ok && t.target.WantsPassport() {
		switch passportUseOf(req) {
		case passportUnknown:
			// A request whose method is not known gets no passport and is not sent.
			return nil, errors.New("mcpgateway: refused a request whose JSON-RPC method cannot be read: it gets no passport and is not sent")
		case passportCarry:
			// The passport goes to the target's host only. An org's server gets it over https (or loopback) only;
			// Koinon's own tool servers take it on the in-cluster URL of the chart, which only the gateway reaches.
			if u, perr := url.Parse(t.target.URL); perr != nil || u.Host != req.URL.Host {
				return nil, errors.New("mcpgateway: refused to send a passport to another host")
			}
			if !t.target.TrustsAgentHeader() && !credentialSafeURL(req.URL.String()) {
				return nil, errors.New("mcpgateway: refused to send a passport over a URL that is not https")
			}
			req.Header.Set(gateway.PassportHeader, pass)
		case passportNone:
		}
	}
	if cred.Header == "" {
		return t.base.RoundTrip(req)
	}
	// Never send the credential to another host than the target's, even after a redirect, and
	// never in clear text.
	if u, perr := url.Parse(t.target.URL); perr != nil || u.Host != req.URL.Host {
		return nil, errors.New("mcpgateway: refused to send a credential to another host")
	}
	if !credentialSafeURL(req.URL.String()) {
		return nil, errors.New("mcpgateway: refused to send a credential over a URL that is not https")
	}
	req.Header.Set(cred.Header, cred.Value)
	resp, err := t.base.RoundTrip(req)
	if err != nil || cred.Kind != CredentialSignIn {
		return resp, err
	}
	if insufficientScope(resp) {
		return nil, t.refuse(req.Context(), resp, cred, SignInScope)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	return t.afterUnauthorized(req, resp, cred)
}

// insufficientScope says the target answered 403 with the bearer error insufficient_scope (RFC 6750 section 3.1): the
// token is good, but the sign-in does not grant what the call needs. Only a new sign-in with more scope helps. Each
// field of WWW-Authenticate can hold a list of challenges (RFC 9110 section 11.6.1); one Bearer challenge whose
// error parameter is insufficient_scope is enough. A field that does not parse counts as no such challenge.
func insufficientScope(resp *http.Response) bool {
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	for _, h := range resp.Header.Values("WWW-Authenticate") {
		challenges, err := oauthex.ParseWWWAuthenticate([]string{h})
		if err != nil {
			continue
		}
		for _, c := range challenges {
			if strings.EqualFold(c.Scheme, "bearer") && c.Params["error"] == "insufficient_scope" {
				return true
			}
		}
	}
	return false
}

// refuse ends a call whose target refused the sign-in token of used for good: the source sets the sign-in
// needs_sign_in, and the caller gets the clean error of check 3 with detail. No other request is sent.
func (t *credentialTransport) refuse(ctx context.Context, resp *http.Response, used Credential, detail string) error {
	drain(resp)
	if src, ok := t.src.(unauthorizedSource); ok {
		src.refused(ctx, t.target, used, detail)
	}
	return &SignInError{Detail: detail}
}

// afterUnauthorized handles a 401 of the target to a sign-in token (ADR 0096 A1.5): the source reads the sign-in
// again and gives a newer token that another copy stored, or refreshes it once, and the request is sent once more
// with the new token. A 401 to that token, or a sign-in that cannot be used, is a [*SignInError]: the caller gets
// the clean error of check 3, and no third request is sent.
func (t *credentialTransport) afterUnauthorized(req *http.Request, resp *http.Response, used Credential) (*http.Response, error) {
	src, ok := t.src.(unauthorizedSource)
	if !ok || (req.Body != nil && req.GetBody == nil) {
		return resp, nil
	}
	cred, err := src.unauthorized(req.Context(), t.target, t.agent, used)
	if errors.Is(err, errNoRetry) {
		return resp, nil
	}
	drain(resp)
	if err != nil {
		return nil, err
	}
	if cred.Header == "" {
		return nil, &SignInError{Detail: SignInNoOther}
	}
	again := req.Clone(req.Context())
	if req.GetBody != nil {
		if again.Body, err = req.GetBody(); err != nil {
			return nil, err
		}
	}
	again.Header.Set(cred.Header, cred.Value)
	resp, err = t.base.RoundTrip(again)
	switch {
	case err != nil:
		return resp, err
	case insufficientScope(resp):
		return nil, t.refuse(req.Context(), resp, cred, SignInScope)
	case resp.StatusCode == http.StatusUnauthorized:
		// A 401 to the token after the re-read and a refresh: a person must sign in again (decision 2.2).
		return nil, t.refuse(req.Context(), resp, cred, SignInRefused)
	}
	return resp, nil
}

// drain reads a little of a response that is not used and closes it, so its connection can be used again.
func drain(resp *http.Response) {
	_, _ = io.CopyN(io.Discard, resp.Body, 4<<10)
	_ = resp.Body.Close()
}

// credentialSafeURL says a credential may travel to raw (see gateway.CredentialSafeURL).
func credentialSafeURL(raw string) bool { return gateway.CredentialSafeURL(raw) }

// passportUse is what the credential transport does with a request that may carry a passport.
type passportUse int

const (
	// passportNone: the request goes without a passport.
	passportNone passportUse = iota
	// passportCarry: the request is a tools/call or a tools/list and carries the passport.
	passportCarry
	// passportUnknown: a POST whose JSON-RPC method the transport cannot read. It is not sent.
	passportUnknown
)

// passportUseOf reads req. Only a tools/call and a tools/list carry a passport (ADR 0073 amendment 2026-12-14, D4.2). A
// message that the SDK sends with the context of a call (notifications/cancelled) does not. A request that has no
// method by design goes without a passport: the GET of the stream, the DELETE at the end of the session, and a
// JSON-RPC response (an object with an id and a result or an error). A POST whose method cannot be read (no GetBody,
// a body that is not one JSON-RPC object) is passportUnknown.
func passportUseOf(req *http.Request) passportUse {
	if req.Method != http.MethodPost {
		return passportNone
	}
	if req.GetBody == nil {
		return passportUnknown
	}
	body, err := req.GetBody()
	if err != nil {
		return passportUnknown
	}
	defer func() { _ = body.Close() }()
	var msg map[string]json.RawMessage
	// GetBody gives the SDK's request body again, from memory.
	if json.NewDecoder(body).Decode(&msg) != nil || msg == nil {
		return passportUnknown
	}
	raw, ok := msg["method"]
	if !ok {
		_, id := msg["id"]
		_, result := msg["result"]
		_, rpcErr := msg["error"]
		if id && (result || rpcErr) {
			return passportNone
		}
		return passportUnknown
	}
	var method string
	if json.Unmarshal(raw, &method) != nil {
		return passportUnknown
	}
	if method == PassportScopeCall || method == PassportScopeList {
		return passportCarry
	}
	return passportNone
}
