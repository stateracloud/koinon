// SPDX-License-Identifier: Apache-2.0

package substrateauthz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/execution"
)

// Client asks the provisioner for an org atespace. It implements the substrate driver's Provisioner.
type Client struct {
	// URL is the provisioner's base URL, for example http://koinon-provisioner.koinon.svc:8086.
	URL string
	// TokenFile holds a projected ServiceAccount token whose audience is the provisioner's. It is read again on
	// every call, so a rotated token is picked up.
	TokenFile string
	HTTP      *http.Client
}

// EnsureAtespace implements the substrate driver's Provisioner. Any error is for the caller to retry.
func (c *Client) EnsureAtespace(ctx context.Context, name string) error {
	_, err := c.post(ctx, AtespacesPath, name, 30*time.Second)
	return err
}

// CleanLegacyAtespace asks the provisioner for one bounded step of the removal of an atespace of the old form
// (issue #1563). The error is [execution.ErrForeign] for HTTP 409 and [execution.ErrUnproven] for 422: the
// atespace is left alone, and the caller reports it. A 409 with [RefusalBorrowed] is [execution.ErrBorrowed]: an
// actor borrows a tag, and the caller retries with a backoff as for any other error.
func (c *Client) CleanLegacyAtespace(ctx context.Context, name string) (CleanupStep, error) {
	body, err := c.post(ctx, LegacyAtespacesPath, name, 2*time.Minute)
	if err != nil {
		return "", err
	}
	var out struct {
		Step CleanupStep `json:"step"`
	}
	if err := json.Unmarshal(body, &out); err != nil || !out.Step.Valid() {
		return "", fmt.Errorf("the provisioner answered a step that is not one: %q", strings.TrimSpace(string(body)))
	}
	return out.Step, nil
}

// post sends one request and returns the body of a 200 answer.
func (c *Client) post(ctx context.Context, path, name string, bound time.Duration) ([]byte, error) {
	tok, err := os.ReadFile(c.TokenFile) //nolint:gosec // the path is the operator's flag, a projected token
	if err != nil {
		return nil, fmt.Errorf("read the provisioner token: %w", err)
	}
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(body)) //nolint:gosec // the URL is the operator's flag, the in-cluster provisioner
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req) //nolint:gosec // see the request above
	if err != nil {
		return nil, fmt.Errorf("ask the provisioner: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	switch resp.StatusCode {
	case http.StatusOK:
		return msg, nil
	case http.StatusConflict:
		if resp.Header.Get(RefusalHeader) == RefusalBorrowed {
			return nil, fmt.Errorf("%w: the provisioner answered 409: %s", execution.ErrBorrowed, strings.TrimSpace(string(msg)))
		}
		return nil, fmt.Errorf("%w: the provisioner answered 409: %s", execution.ErrForeign, strings.TrimSpace(string(msg)))
	case http.StatusUnprocessableEntity:
		return nil, fmt.Errorf("%w: the provisioner answered 422: %s", execution.ErrUnproven, strings.TrimSpace(string(msg)))
	}
	return nil, fmt.Errorf("the provisioner answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
}
