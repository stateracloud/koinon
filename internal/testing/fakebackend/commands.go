// SPDX-License-Identifier: Apache-2.0

package fakebackend

import (
	"context"
	"io"
	"sync"

	"github.com/stateracloud/koinon/internal/execution"
)

// Command stands in for a program that Exec runs. It reads stdin until EOF or until it has what it
// needs, and returns the exit code. ctx ends when the caller closes the process.
type Command func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int

// UploadHandler stands in for the extraction of an upload archive into dest. A non-zero exit
// code makes Upload fail, with what the handler wrote to stderr.
type UploadHandler func(ctx context.Context, dest string, archive io.Reader, stderr io.Writer) int

// Handle sets the program that Exec runs for a command whose first element is name. A command
// without a program is run by the wrapped fake, which copies its stdin to its stdout.
func (b *Backend) Handle(name string, cmd Command) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.commands == nil {
		b.commands = map[string]Command{}
	}
	b.commands[name] = cmd
}

// HandleUpload sets the extractor that Upload runs. Without one, the wrapped fake keeps the files.
func (b *Backend) HandleUpload(h UploadHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.upload = h
}

// handlerProcess is an [execution.Process] that runs a [Command].
type handlerProcess struct {
	stdin  *io.PipeWriter
	stdout *io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	code   int
	closed bool
	exited bool
}

func startCommand(ctx context.Context, cmd Command, req execution.ExecRequest) *handlerProcess {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	p := &handlerProcess{stdin: inW, stdout: outR, cancel: cancel, done: make(chan struct{})}
	stderr := req.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	go func() {
		code := cmd(ctx, req.Command[1:], inR, outW, stderr)
		p.mu.Lock()
		p.code, p.exited = code, true
		p.mu.Unlock()
		// A process that exits does not fail a late write to its stdin (a real exec drops it): drain until the caller closes it.
		go func() { _, _ = io.Copy(io.Discard, inR) }()
		_ = outW.Close()
		close(p.done)
	}()
	return p
}

func (p *handlerProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *handlerProcess) Stdout() io.Reader     { return p.stdout }

func (p *handlerProcess) Wait() (int, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, execution.ErrStreamClosed
	}
	return p.code, nil
}

func (p *handlerProcess) Close() error {
	p.mu.Lock()
	if !p.exited {
		p.closed = true
	}
	p.mu.Unlock()
	p.cancel()
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	<-p.done
	return nil
}
