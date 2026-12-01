// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"context"
	"io"
	"net/http"

	"github.com/stateracloud/koinon/internal/audit"
)

// SetAuditExporter replaces what GET /audit/export streams (audit.Export) and sets a hook that
// runs as the export goroutine ends. Tests only; call it before the first request.
func SetAuditExporter(s *Server, export func(ctx context.Context, w io.Writer, sc audit.ExportScope, fromSeq int64) error, done func()) {
	s.exportAudit, s.exportDone = export, done
}

// Problem exposes the error mapper to the external test package.
func Problem(s *Server, err error) (int, Error) { return s.problem(err) }

// WithStatusRecorder runs h behind the response wrapper of the authenticated handler. Tests only.
func WithStatusRecorder(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(&statusRecorder{ResponseWriter: w, status: http.StatusOK}, r)
	})
}
