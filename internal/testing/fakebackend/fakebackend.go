// SPDX-License-Identifier: Apache-2.0

// Package fakebackend is an in-memory [execution.Compute] for the specs of the reconciler and of
// koinon-agentd. It wraps [executiontest.Fake] and adds what those specs need: a count of every
// call, queued faults, blocked deletes, a recording of the sandbox specs and
// control of a sandbox's phase and condition.
//
// It exposes the [execution.Compute] methods and nothing else: it
// is not a [execution.Suspender] or a [execution.Snapshotter], so the reconciler stops and starts a
// sandbox as it does on a driver that has no suspend.
package fakebackend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/executiontest"
)

type key struct{ workspace, name string }

// Backend is the fake. The zero value is not usable; call New.
type Backend struct {
	inner *executiontest.Fake

	mu     sync.Mutex
	calls  map[string]int
	faults map[string][]error
	block  chan struct{}
	specs  map[key]execution.SandboxSpec
	execs  []execution.ExecRequest

	commands map[string]Command
	upload   UploadHandler
}

var _ execution.Compute = (*Backend)(nil)

// New returns an empty backend.
func New() *Backend {
	return &Backend{
		inner:  executiontest.NewFake(),
		calls:  map[string]int{},
		faults: map[string][]error{},
		specs:  map[key]execution.SandboxSpec{},
	}
}

// enter counts a call and returns a queued fault.
func (b *Backend) enter(method string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls[method]++
	if q := b.faults[method]; len(q) > 0 {
		b.faults[method] = q[1:]
		return q[0]
	}
	return nil
}

// FailNext makes the next call to method (for example "CreateSandbox") return err. Errors queue up in
// order.
func (b *Backend) FailNext(method string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.faults[method] = append(b.faults[method], err)
}

// BlockDeletes holds every DeleteSandbox call, from now until release is called, after counting it and
// before it changes anything, like a delete that waits for the pods to end. A call whose context ends
// returns that context's error.
func (b *Backend) BlockDeletes() (release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan struct{})
	b.block = ch
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

// Calls returns how often method has been called.
func (b *Backend) Calls(method string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[method]
}

// Sandbox returns the sandbox, or nil when it does not exist.
func (b *Backend) Sandbox(workspace, name string) *execution.Sandbox {
	sb, err := b.inner.GetSandbox(context.Background(), workspace, name)
	if err != nil {
		return nil
	}
	return &sb
}

// Spec returns the spec that a sandbox was created from.
func (b *Backend) Spec(workspace, name string) (execution.SandboxSpec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.specs[key{workspace, name}]
	return s, ok
}

// Execs returns the exec requests received, oldest first.
func (b *Backend) Execs() []execution.ExecRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]execution.ExecRequest(nil), b.execs...)
}

// SetPhase forces a sandbox's phase, for example to simulate an infrastructure stop.
func (b *Backend) SetPhase(workspace, name string, phase execution.Phase) {
	b.inner.SetPhase(workspace, name, phase)
}

// SetCondition sets a sandbox's reason and message, to simulate an image pull failure, an admission
// refusal or an unschedulable pod.
func (b *Backend) SetCondition(workspace, name, reason, message string) {
	b.inner.SetCondition(workspace, name, reason, message)
}

// EnsureWorkspace implements [execution.Compute].
func (b *Backend) EnsureWorkspace(ctx context.Context, name string, labels map[string]string) (execution.Workspace, error) {
	if err := b.enter("EnsureWorkspace"); err != nil {
		return execution.Workspace{}, err
	}
	return b.inner.EnsureWorkspace(ctx, name, labels)
}

// CreateSandbox implements [execution.Compute]. A sandbox is ready as soon as it is created.
func (b *Backend) CreateSandbox(ctx context.Context, workspace string, spec execution.SandboxSpec) (execution.Sandbox, error) {
	if err := b.enter("CreateSandbox"); err != nil {
		return execution.Sandbox{}, err
	}
	sb, err := b.inner.CreateSandbox(ctx, workspace, spec)
	if err != nil {
		return sb, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := key{workspace, spec.Name}
	if _, ok := b.specs[k]; !ok {
		b.specs[k] = spec
	}
	return sb, nil
}

// GetSandbox implements [execution.Compute].
func (b *Backend) GetSandbox(ctx context.Context, workspace, name string) (execution.Sandbox, error) {
	if err := b.enter("GetSandbox"); err != nil {
		return execution.Sandbox{}, err
	}
	return b.inner.GetSandbox(ctx, workspace, name)
}

// StartSandbox implements [execution.Compute].
func (b *Backend) StartSandbox(ctx context.Context, workspace, name string) (execution.Sandbox, error) {
	if err := b.enter("StartSandbox"); err != nil {
		return execution.Sandbox{}, err
	}
	return b.inner.StartSandbox(ctx, workspace, name)
}

// StopSandbox implements [execution.Compute].
func (b *Backend) StopSandbox(ctx context.Context, workspace, name string) (execution.Sandbox, error) {
	if err := b.enter("StopSandbox"); err != nil {
		return execution.Sandbox{}, err
	}
	return b.inner.StopSandbox(ctx, workspace, name)
}

// DeleteSandbox implements [execution.Compute].
func (b *Backend) DeleteSandbox(ctx context.Context, workspace, name string) (execution.DeleteOutcome, error) {
	err := b.enter("DeleteSandbox")
	b.mu.Lock()
	block := b.block
	b.mu.Unlock()
	if err != nil {
		return execution.DeleteAbsent, err
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return execution.DeleteAbsent, ctx.Err()
		}
	}
	out, err := b.inner.DeleteSandbox(ctx, workspace, name)
	if err == nil {
		b.mu.Lock()
		delete(b.specs, key{workspace, name})
		b.mu.Unlock()
	}
	return out, err
}

// Exec implements [execution.Compute]. The process copies its stdin to its stdout.
func (b *Backend) Exec(ctx context.Context, workspace, sandbox string, req execution.ExecRequest) (execution.Process, error) {
	if err := b.enter("Exec"); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.execs = append(b.execs, req)
	var cmd Command
	if len(req.Command) > 0 {
		cmd = b.commands[req.Command[0]]
	}
	b.mu.Unlock()
	if cmd != nil {
		if _, err := b.inner.GetSandbox(ctx, workspace, sandbox); err != nil {
			return nil, err
		}
		return startCommand(ctx, cmd, req), nil
	}
	return b.inner.Exec(ctx, workspace, sandbox, req)
}

// Upload implements [execution.Compute].
func (b *Backend) Upload(ctx context.Context, workspace, sandbox, destDir string, tar io.Reader) error {
	if err := b.enter("Upload"); err != nil {
		return err
	}
	b.mu.Lock()
	h := b.upload
	b.mu.Unlock()
	if h != nil {
		if _, err := b.inner.GetSandbox(ctx, workspace, sandbox); err != nil {
			return err
		}
		var stderr bytes.Buffer
		src := &errRecorder{r: tar}
		if code := h(ctx, destDir, src, &stderr); code != 0 {
			// Like a real upload channel, wrap the error the archive stream ended with, so a caller can match it.
			if src.err != nil {
				return fmt.Errorf("upload to %s exited %d: %s: %w", destDir, code, stderr.String(), src.err)
			}
			return fmt.Errorf("upload to %s exited %d: %s", destDir, code, stderr.String())
		}
		return nil
	}
	return b.inner.Upload(ctx, workspace, sandbox, destDir, tar)
}

// Image returns the image that a sandbox was created from, or "" when it does not exist.
func (b *Backend) Image(workspace, name string) string {
	s, _ := b.Spec(workspace, name)
	return s.Image
}

// errRecorder remembers the first read error other than io.EOF.
type errRecorder struct {
	r   io.Reader
	err error
}

func (e *errRecorder) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && e.err == nil {
		e.err = err
	}
	return n, err
}
