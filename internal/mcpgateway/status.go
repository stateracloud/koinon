// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"bytes"
	"io"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/stateracloud/koinon/internal/gateway/failkind"
)

// maxStatusBody is the most of an HTTP error answer that statusTransport reads to look for a JSON-RPC error.
const maxStatusBody = 64 << 10

// statusTransport turns an HTTP error answer (status 400 or more) to a POST into a *failkind.StatusError, so the
// call records the status class (issue #1840). The Go SDK client gives such an answer only as text. An answer
// whose body is a JSON-RPC error passes on unchanged: the SDK reads that error, and the call records it as
// jsonrpc. Only POST is changed: the SDK reads the status of its other requests itself (a 405 to a GET of
// the standalone stream). The SDK wraps the error of its HTTP client with %w, so errors.As finds it.
type statusTransport struct{ base http.RoundTripper }

func (t *statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || req.Method != http.MethodPost || resp.StatusCode < 400 {
		return resp, err
	}
	head, readErr := io.ReadAll(io.LimitReader(resp.Body, maxStatusBody))
	if readErr == nil {
		if msg, derr := jsonrpc.DecodeMessage(head); derr == nil {
			if r, ok := msg.(*jsonrpc.Response); ok && r.Error != nil {
				resp.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
				return resp, nil
			}
		}
	}
	_ = resp.Body.Close()
	return nil, &failkind.StatusError{Code: resp.StatusCode}
}
