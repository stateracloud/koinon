// SPDX-License-Identifier: Apache-2.0

package githubtools

import (
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StatefulHandler serves the server with sessions kept in this process, as Handler did before #1951.
// A spec uses it as a stateful target of the gateway.
func (s *Server) StatefulHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
}
