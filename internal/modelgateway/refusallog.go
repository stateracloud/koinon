// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"log/slog"
	"sync"
	"time"
)

// refusalLogWindow is how often the line of one refusal reason is written at most.
const refusalLogWindow = time.Minute

// refusalLog writes the Info line of a refused request: at most one line per reason in a window, so a client
// that repeats a bad request cannot fill the log (issue #1840). The next line of the reason says how many lines
// it held back. The counter Refusals counts each refusal.
type refusalLog struct {
	logger *slog.Logger
	now    func() time.Time

	mu   sync.Mutex
	last map[string]refusalWindow
}

type refusalWindow struct {
	at         time.Time
	suppressed int
}

// write logs the refusal of the agent ("" before the key is known) for the reason, unless the reason already has
// a line in this window. attrs adds key-value pairs to the line.
func (l *refusalLog) write(reason, agent string, attrs ...any) {
	now := l.now()
	l.mu.Lock()
	w, seen := l.last[reason]
	if seen && now.Sub(w.at) < refusalLogWindow {
		w.suppressed++
		l.last[reason] = w
		l.mu.Unlock()
		return
	}
	if l.last == nil {
		l.last = map[string]refusalWindow{}
	}
	l.last[reason] = refusalWindow{at: now}
	l.mu.Unlock()
	args := append([]any{"reason", reason, "agent", agent}, attrs...)
	if w.suppressed > 0 {
		args = append(args, "suppressed", w.suppressed)
	}
	l.logger.Info("refused a model request", args...)
}
