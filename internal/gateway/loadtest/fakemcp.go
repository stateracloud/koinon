// SPDX-License-Identifier: Apache-2.0

package loadtest

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// FakeMCPToken is the credential the fake MCP server expects. It is obviously fake.
const FakeMCPToken = "koinon_test_not-a-real-token-load"

// FakeMCP is a running cmd/koinon-fakemcp process.
type FakeMCP struct{ *process }

// StartFakeMCP builds cmd/koinon-fakemcp and starts it with the load tools on a free port. The
// build uses the module that contains the working directory. Stop ends it.
func StartFakeMCP(ctx context.Context) (*FakeMCP, error) {
	p, err := startProcess(ctx, "koinon-fakemcp", func(addr string) []string {
		return []string{"-addr", addr, "-value", FakeMCPToken, "-load-tools"}
	})
	if err != nil {
		return nil, err
	}
	return &FakeMCP{p}, nil
}

// process is a test server built from cmd/<name> and run on a free port.
type process struct {
	// Port is the TCP port it listens on, on every interface.
	Port int
	cmd  *exec.Cmd
	dir  string
}

// startProcess builds cmd/name, starts it with args(listen address) and waits until it listens.
func startProcess(ctx context.Context, name string, args func(addr string) []string) (*process, error) {
	dir, err := os.MkdirTemp("", "koinon-load-"+name+"-")
	if err != nil {
		return nil, err
	}
	bin := filepath.Join(dir, name)
	//nolint:gosec // fixed arguments, an output path this function made
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/stateracloud/koinon/cmd/"+name).CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("build %s: %w: %s", name, err, out)
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "0.0.0.0:0")
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	// The process outlives the call's context (WithoutCancel) and Stop ends it.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), bin, args("0.0.0.0:"+strconv.Itoa(port))...) //nolint:gosec // a binary this function built
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	p := &process{Port: port, cmd: cmd, dir: dir}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err == nil {
			_ = c.Close()
			return p, nil
		}
		select {
		case <-ctx.Done():
			p.Stop()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	p.Stop()
	return nil, fmt.Errorf("%s did not listen on port %d", name, port)
}

// Stop ends the process and removes its binary.
func (p *process) Stop() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	_ = os.RemoveAll(p.dir)
}
