// SPDX-License-Identifier: Apache-2.0

package credentialroute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/stateracloud/koinon/internal/gateway"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
)

// ErrNotFound is the answer of koinon-api for a credential that it does not give (no such envelope, no stored
// revision that names it, or a half that does not serve it).
var ErrNotFound = errors.New("credentialroute: koinon-api does not give this credential")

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
}

// Client is the gateway's side of the route.
type Client struct {
	api     gatewayv1alpha1connect.GatewayCredentialServiceClient
	copyID  string
	timeout time.Duration
}

// NewClient returns a Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("credentialroute: the URL of koinon-api is required")
	}
	if cfg.Token == nil {
		return nil, errors.New("credentialroute: a token source is required")
	}
	if cfg.CopyID == "" {
		return nil, errors.New("credentialroute: a copy id is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := &http.Client{}
	if cfg.HTTP != nil {
		c := *cfg.HTTP
		hc = &c
	}
	// The token goes to koinon-api only: never follow a redirect to another host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = bearer{base: base, token: cfg.Token}
	return &Client{
		api:     gatewayv1alpha1connect.NewGatewayCredentialServiceClient(connect.NewClient(connecthttp.NewTransport(hc, cfg.URL, connecthttp.WithSendMaxBytes(maxMessageBytes)))),
		copyID:  cfg.CopyID,
		timeout: cfg.Timeout,
	}, nil
}

// Fetch asks for the envelopes of refs (at most gateway.MaxFetchRefs). The result has one entry for each ref:
// the envelope bytes, or ErrNotFound as its error. The call itself fails (nil map, an error) when koinon-api
// cannot be reached or refuses the copy; the text names no envelope.
func (c *Client) Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]FetchResult, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > gateway.MaxFetchRefs {
		return nil, fmt.Errorf("credentialroute: at most %d credentials in one call", gateway.MaxFetchRefs)
	}
	req := &gwv1.FetchCredentialsRequest{CopyId: c.copyID, Refs: make([]*gwv1.SealedRef, len(refs))}
	for i, r := range refs {
		req.Refs[i] = &gwv1.SealedRef{OrgId: r.OrgID, Id: r.ID, Hash: r.Hash}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.api.FetchCredentials(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("credentialroute: koinon-api did not give the credentials: %w", err)
	}
	if len(res.GetCredentials()) != len(refs) {
		return nil, errors.New("credentialroute: koinon-api answered for another number of credentials than asked")
	}
	out := make(map[gateway.SealedRef]FetchResult, len(refs))
	for i, fc := range res.GetCredentials() {
		// The answer is in the order of the request; the ref in it is not trusted.
		r := refs[i]
		if fc.GetStatus() == gwv1.FetchStatus_FETCH_STATUS_OK {
			out[r] = FetchResult{Envelope: fc.GetEnvelope()}
		} else {
			out[r] = FetchResult{Err: ErrNotFound}
		}
	}
	return out, nil
}

// FetchResult is the answer for one credential.
type FetchResult struct {
	Envelope []byte
	Err      error
}

type bearer struct {
	base  http.RoundTripper
	token func() (string, error)
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.token()
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.base.RoundTrip(r)
}
