// SPDX-License-Identifier: Apache-2.0

package passportroute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/project"
)

// DefaultTimeout bounds one request of the Client.
const DefaultTimeout = 10 * time.Second

// The fixed reasons of the errors of Client.Mint that the gateway decides itself.
const (
	// NoSigningKey is the reason of ErrNoSigningKey (P2.4).
	NoSigningKey = "no_signing_key"
	// ReasonIssuer: iss is not the install's issuer.
	ReasonIssuer = "issuer"
	// ReasonAudience: aud is not exactly the audience asked for.
	ReasonAudience = "audience"
	// ReasonLifetime: exp or iat is absent or not a time, or exp - iat is not above zero and at most 900 s.
	ReasonLifetime = "lifetime"
	// ReasonIssuedAt: iat is more than 60 s from the gateway's clock.
	ReasonIssuedAt = "issued_at"
	// ReasonKeyExpiring: exp is after the time until which the current key may sign (P1.5).
	ReasonKeyExpiring = "key_expiring"
	// ReasonMalformed: the payload is not one JSON object with unique member names.
	ReasonMalformed = "malformed"
	// ReasonTooLong: the passport would be longer than the passport profile allows.
	ReasonTooLong = "too_long"
	// ReasonUnknown: koinon-api refused with a code that this build does not know.
	ReasonUnknown = "unknown"
	// ReasonSubject: sub is absent, not a string, or empty (RFC 8725 section 3.8).
	ReasonSubject = "subject"
	// ReasonID: jti is not passport.IDLen characters of the base64url alphabet (P5.2).
	ReasonID = "jti"
	// ReasonScope: the scope claim is not exactly the scope of the request (D4).
	ReasonScope = "scope"
	// ReasonTool: the tool claim is not exactly the tool of the request (D4).
	ReasonTool = "tool"
	// ReasonInvalidRequest: koinon-api rejected the request (it names no actor of koinon-api's records). The request
	// does not pass on a later try.
	ReasonInvalidRequest = "invalid_request"
)

// The errors of Client.Mint. Reason gives the fixed reason of each.
var (
	// ErrRefused means koinon-api refused the mint. Its reason is one of the refusal reasons of P2.2.
	ErrRefused = errors.New("passportroute: koinon-api refused the passport")
	// ErrPayload means the payload of koinon-api failed a check of the gateway, which signs nothing then. Its
	// reason is one of the Reason constants above.
	ErrPayload = errors.New("passportroute: the passport payload failed a check")
	// ErrNoSigningKey means this copy holds no current passport signing key.
	ErrNoSigningKey = errors.New("passportroute: no current passport signing key")
)

type reasoned struct {
	kind   error
	reason string
}

func (e *reasoned) Error() string { return e.kind.Error() + ": " + e.reason }

func (e *reasoned) Is(target error) bool { return target == e.kind }

// Reason is the fixed reason of an error of Client.Mint: the refusal reason of koinon-api, the failed check of the
// payload, NoSigningKey, or the refusal reason of the verifier (passport.Reason). It is "" for any other error.
func Reason(err error) string {
	var r *reasoned
	if errors.As(err, &r) {
		return r.reason
	}
	if errors.Is(err, passport.ErrInvalid) || errors.Is(err, passport.ErrUnavailable) {
		return passport.Reason(err)
	}
	return ""
}

// Transient gives the class of a fixed reason of Mint (Reason): transient is true when a later try can pass (see
// reasonTransient). Every other reason is final. known is
// false for a reason that Mint does not give.
func Transient(reason string) (transient, known bool) {
	transient, known = reasonTransient[reason]
	if !known {
		_, known = refusals[reason]
	}
	return transient, known
}

// Reasons are all fixed reasons that Reason gives: the refusals of the token service, the reasons of the checks of
// the payload, NoSigningKey and the reasons of the verifier (passport.Reasons).
func Reasons() []string {
	out := make([]string, 0, len(refusals)+len(clientReasons)+len(passport.Reasons()))
	for r := range refusals {
		out = append(out, r)
	}
	out = append(out, clientReasons...)
	return append(out, passport.Reasons()...)
}

// clientReasons are the reasons of this file; a spec checks that it holds each constant.
var clientReasons = []string{
	NoSigningKey, ReasonIssuer, ReasonAudience, ReasonLifetime, ReasonIssuedAt, ReasonKeyExpiring, ReasonMalformed,
	ReasonTooLong, ReasonUnknown, ReasonInvalidRequest, ReasonSubject, ReasonID, ReasonScope, ReasonTool,
}

// reasonTransient classifies the reasons of Mint that are not refusals of the token service. Every refusal of the token
// service (refusals) is final. A later try can pass when the signer holds no key that may sign now, the key expires
// before the passport would, the key table could not be read, or the key table of the verifier does not hold the key
// that signs now yet.
var reasonTransient = map[string]bool{
	NoSigningKey:                             true,
	ReasonKeyExpiring:                        true,
	passport.Reason(passport.ErrUnavailable): true,
	passport.Reason(passport.ErrUnknownKey):  true,

	ReasonIssuer: false, ReasonAudience: false, ReasonLifetime: false, ReasonIssuedAt: false, ReasonMalformed: false,
	ReasonTooLong: false, ReasonUnknown: false, ReasonInvalidRequest: false, ReasonSubject: false, ReasonID: false,
	ReasonScope: false, ReasonTool: false,
	passport.Reason(passport.ErrAlgorithm): false, passport.Reason(passport.ErrType): false,
	passport.Reason(passport.ErrHeader): false, passport.Reason(passport.ErrSignature): false,
	passport.Reason(passport.ErrExpired): false, passport.Reason(passport.ErrNotYetValid): false,
	passport.Reason(passport.ErrInvalid): false,
}

func payloadError(reason string) error { return &reasoned{ErrPayload, reason} }

// Signer holds the current passport signing key. *passportkeys.Keeper is one.
type Signer interface {
	// Watch returns the key that signs now (nil when there is none), the time until which it may sign, and a
	// channel that closes at the next change of the key.
	Watch() (*jws.PassportSigner, time.Time, <-chan struct{})
}

// Verifier gives a passport verifier for one audience, on the key table of the gateway (P3.6). *passport.Verifier
// is one.
type Verifier interface {
	WithAudience(audience string) (*passport.Verifier, error)
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// URL is the base URL of koinon-api's internal listener (the State stream's).
	URL string
	// Token returns the gateway pod's projected token; it is read on every request.
	Token func() (string, error)
	// CopyID is the id of this gateway process (stateclient.NewCopyID).
	CopyID string
	// HTTP is the base client; nil is a plain one.
	HTTP *http.Client
	// Timeout bounds one request (DefaultTimeout when <= 0).
	Timeout time.Duration
	// Issuer is the install's issuer, from the gateway's own settings: never from koinon-api's answer.
	Issuer string
	// Keys holds the current signing key.
	Keys Signer
	// Verifier checks each signed passport against the published keys of the key table before the client gives
	// it out.
	Verifier Verifier
	// Now is the clock. Nil means time.Now. It is for tests.
	Now func() time.Time
	// Log gets one line with the jti and the kid of each passport that the client gives out. Nil is slog.Default().
	Log *slog.Logger
}

// Client is the gateway's side of the route: it asks koinon-api for the payload of a passport, checks it and signs
// it (P2.4).
type Client struct {
	api      gatewayv1alpha1connect.GatewayPassportServiceClient
	copyID   string
	timeout  time.Duration
	issuer   string
	keys     Signer
	verifier Verifier
	now      func() time.Time
	log      *slog.Logger
}

// NewClient returns a Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	switch {
	case cfg.URL == "":
		return nil, errors.New("passportroute: the URL of koinon-api is required")
	case cfg.Token == nil:
		return nil, errors.New("passportroute: a token source is required")
	case cfg.CopyID == "":
		return nil, errors.New("passportroute: a copy id is required")
	case cfg.Issuer == "" || passport.IssuerOf(cfg.Issuer) != cfg.Issuer:
		return nil, fmt.Errorf("passportroute: the issuer %q is not an origin (scheme and host only)", cfg.Issuer)
	case cfg.Keys == nil:
		return nil, errors.New("passportroute: a key holder is required")
	case cfg.Verifier == nil:
		return nil, errors.New("passportroute: a verifier is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := &http.Client{}
	if cfg.HTTP != nil {
		*hc = *cfg.HTTP
	}
	// The token goes to koinon-api only: never follow a redirect to another host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = bearer{base: base, token: cfg.Token}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Client{
		api:     gatewayv1alpha1connect.NewGatewayPassportServiceClient(connect.NewClient(connecthttp.NewTransport(hc, cfg.URL, connecthttp.WithSendMaxBytes(maxMessageBytes)))),
		copyID:  cfg.CopyID,
		timeout: cfg.Timeout,
		issuer:  cfg.Issuer,
		keys:    cfg.Keys,
		now:     now,
		log:     log,

		verifier: cfg.Verifier,
	}, nil
}

// bearer puts the pod's projected token on each request.
type bearer struct {
	base  http.RoundTripper
	token func() (string, error)
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.token()
	if err != nil {
		return nil, fmt.Errorf("passportroute: read the pod token: %w", err)
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.base.RoundTrip(r)
}

// Request is the actor of the passport (from the State) and its one audience and scope.
type Request struct {
	Org, Agent, Run, Audience, Scope, ApprovalScope, Tool string
	// Approval and ArgsSHA256 name the approval of an executor's call and the hash of its arguments (D3.2).
	Approval, ArgsSHA256 string
	// Discovery asks for the prober's discovery passport (D5.2).
	Discovery bool
}

// Passport is a signed passport and the times that the passport cache needs.
type Passport struct {
	// Token is the compact JWS.
	Token string
	// ID is the jti.
	ID string
	// IssuedAt and Expiry are iat and exp.
	IssuedAt, Expiry time.Time
}

// Mint asks koinon-api for the payload of a passport for r, checks it and signs it unchanged with the current key
// (P2.4). It refuses a payload whose iss is not the install's issuer, whose aud is not exactly r.Audience, whose
// exp - iat is not above zero and at most 900 s, whose iat is more than 60 s from its own clock, or whose exp is
// after the time until which the current key may sign (P1.5). It takes the key after koinon-api answers, so a key
// change during the call is seen. Without a current key it returns ErrNoSigningKey, and asks koinon-api for
// nothing when it held none at the start. It gives a passport out only when the verifier on the key table accepts
// it.
func (c *Client) Mint(ctx context.Context, r Request) (Passport, error) {
	if s, _, _ := c.keys.Watch(); s == nil {
		return Passport{}, &reasoned{ErrNoSigningKey, NoSigningKey}
	}
	cctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.api.Mint(cctx, &gwv1.MintRequest{
		CopyId: c.copyID, OrgId: r.Org, AgentId: r.Agent, RunId: r.Run,
		Audience: r.Audience, Scope: r.Scope, ApprovalScopeId: r.ApprovalScope, Tool: r.Tool,
		ApprovalId: r.Approval, ArgsSha256: r.ArgsSHA256, Discovery: r.Discovery,
	})
	if connect.CodeOf(err) == connect.CodeInvalidArgument {
		return Passport{}, &reasoned{ErrRefused, ReasonInvalidRequest}
	}
	if err != nil {
		return Passport{}, fmt.Errorf("passportroute: mint: %w", err)
	}
	if code := res.GetRefusal(); code != gwv1.MintRefusal_MINT_REFUSAL_UNSPECIFIED {
		reason, ok := reasons[code]
		if !ok {
			reason = ReasonUnknown
		}
		return Passport{}, &reasoned{ErrRefused, reason}
	}
	p, err := c.check(res.GetPayload(), r)
	if err != nil {
		return Passport{}, err
	}
	signer, until, _ := c.keys.Watch()
	if signer == nil {
		return Passport{}, &reasoned{ErrNoSigningKey, NoSigningKey}
	}
	// The payload is signed unchanged, so a passport that would outlive the key is refused, not shortened.
	if p.Expiry.After(until) {
		return Passport{}, payloadError(ReasonKeyExpiring)
	}
	p.Token, err = signer.Sign(res.GetPayload())
	switch {
	case errors.Is(err, jws.ErrTooLong):
		return Passport{}, payloadError(ReasonTooLong)
	case err != nil:
		return Passport{}, payloadError(ReasonMalformed)
	}
	v, err := c.verifier.WithAudience(r.Audience)
	if err != nil {
		return Passport{}, err
	}
	if _, err := v.Verify(cctx, p.Token); err != nil {
		return Passport{}, err
	}
	// One line for each passport that leaves the gateway, so the passports of a key can be listed after a rotation
	// (P1.9). It holds the jti and the kid, never the passport.
	c.log.InfoContext(ctx, "passport signed", "jti", p.ID, "kid", signer.KeyID(), "exp", p.Expiry.Unix())
	return p, nil
}

// check applies the checks of P2.4 to the payload, and compares the scope and the tool with r. It reads the claims
// with their exact names.
func (c *Client) check(payload []byte, r Request) (Passport, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return Passport{}, payloadError(ReasonMalformed)
	}
	var iss, aud, sub, jti string
	if !str(m["iss"], &iss) || iss != c.issuer {
		return Passport{}, payloadError(ReasonIssuer)
	}
	if !str(m["aud"], &aud) || aud != r.Audience {
		return Passport{}, payloadError(ReasonAudience)
	}
	iat, okIat := numericDate(m["iat"])
	exp, okExp := numericDate(m["exp"])
	if !okIat || !okExp {
		return Passport{}, payloadError(ReasonLifetime)
	}
	if life := exp.Sub(iat); life <= 0 || life > passport.MaxLifetime {
		return Passport{}, payloadError(ReasonLifetime)
	}
	if d := c.now().Sub(iat); d > passport.Skew || d < -passport.Skew {
		return Passport{}, payloadError(ReasonIssuedAt)
	}
	// sub is required (RFC 8725 section 3.8, JWT-SVID), and jti is the key of the mint row (P2.6).
	if !str(m["sub"], &sub) || sub == "" {
		return Passport{}, payloadError(ReasonSubject)
	}
	if !str(m["jti"], &jti) || !passport.ValidID(jti) {
		return Passport{}, payloadError(ReasonID)
	}
	// The scope and the tool are clear claims of Koinon (P5.3), and the gateway knows both from the request (D4).
	var k map[string]json.RawMessage
	if raw, ok := m[project.Domain]; ok && (json.Unmarshal(raw, &k) != nil || k == nil) {
		return Passport{}, payloadError(ReasonMalformed)
	}
	if !claimIs(k["scope"], r.Scope) {
		return Passport{}, payloadError(ReasonScope)
	}
	if !claimIs(k["tool"], r.Tool) {
		return Passport{}, payloadError(ReasonTool)
	}
	return Passport{ID: jti, IssuedAt: iat, Expiry: exp}, nil
}

// claimIs says whether the optional string claim raw is want: absent when want is empty, else a string equal to it.
func claimIs(raw json.RawMessage, want string) bool {
	if raw == nil {
		return want == ""
	}
	var got string
	return str(raw, &got) && got != "" && got == want
}

// reasons maps each refusal code to the fixed reason of the token service.
var reasons = func() map[gwv1.MintRefusal]string {
	out := make(map[gwv1.MintRefusal]string, len(refusals))
	for reason, code := range refusals {
		out[code] = reason
	}
	return out
}()

// str sets *dst to raw as a JSON string. It returns false when raw is absent or not a string.
func str(raw json.RawMessage, dst *string) bool {
	return raw != nil && json.Unmarshal(raw, dst) == nil
}

// numericDate reads a NumericDate (RFC 7519 section 2): a JSON number of seconds since the epoch, maybe with a
// fraction. null, a string and a negative or huge number are refused. The range check keeps the conversion to
// time.Time from overflowing; the lifetime and iat checks after it refuse such a time too.
func numericDate(raw json.RawMessage) (time.Time, bool) {
	var f float64
	if raw == nil || string(raw) == "null" || json.Unmarshal(raw, &f) != nil || f < 0 || f > 1<<40 {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)), true
}
