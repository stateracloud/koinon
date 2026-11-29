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
	resp, err := c.post(ctx, AtespacesPath, name)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	return answerError(resp)
}

// CleanupLegacyAtespace asks the provisioner to clean up one atespace of the form from before issue #1548
// ([Provisioner.CleanupLegacyAtespace]). A 409 is [execution.ErrForeign]. Any other error is for the caller to
// retry.
func (c *Client) CleanupLegacyAtespace(ctx context.Context, name string) (execution.LegacyCleanup, string, error) {
	resp, err := c.post(ctx, LegacyAtespacesPath, name)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", answerError(resp)
	}
	var out struct {
		Outcome execution.LegacyCleanup `json:"outcome"`
		Reason  string                  `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<12)).Decode(&out); err != nil {
		return "", "", fmt.Errorf("read the provisioner's answer: %w", err)
	}
	switch out.Outcome {
	case execution.LegacyGone, execution.LegacyCleaned, execution.LegacyInProgress, execution.LegacyNotProven:
		return out.Outcome, out.Reason, nil
	}
	return "", "", fmt.Errorf("the provisioner answered an unknown outcome %q", out.Outcome)
}

func (c *Client) post(ctx context.Context, path, name string) (*http.Response, error) {
	tok, err := os.ReadFile(c.TokenFile) //nolint:gosec // the path is the operator's flag, a projected token
	if err != nil {
		return nil, fmt.Errorf("read the provisioner token: %w", err)
	}
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.URL, "/")+path, bytes.NewReader(body)) //nolint:gosec // the URL is the operator's flag, the in-cluster provisioner
	if err != nil {
		cancel()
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
		cancel()
		return nil, fmt.Errorf("ask the provisioner: %w", err)
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

// cancelOnClose ends the request's context when the caller closes the body.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func answerError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("%w: the provisioner answered 409: %s", execution.ErrForeign, strings.TrimSpace(string(msg)))
	}
	return fmt.Errorf("the provisioner answered %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
}
