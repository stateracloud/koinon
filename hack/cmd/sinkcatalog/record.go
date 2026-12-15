// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// recordTimeout bounds one recording: the start of the server, initialize and every page of tools/list.
const recordTimeout = 2 * time.Minute

// maxMessage is the largest JSON-RPC message the recorder reads from a server.
const maxMessage = 8 << 20

// Spawn is how Record starts one server.
type Spawn struct {
	// Argv starts the server over stdio. In the scheduled check it is a docker run of ContainerCommand.
	Argv []string
	// Env is added to the minimal environment: PATH, and HOME set to Dir.
	Env []string
	// Dir is the working directory and HOME of Argv, a new empty directory.
	Dir string
	// Kill, when set, runs (with the same environment) after the process group of Argv is killed: for a
	// container, it removes the container, which the kill of the docker client alone does not stop.
	Kill []string
}

// killTimeout bounds the Kill command.
const killTimeout = 30 * time.Second

// Record starts an MCP server over stdio, sends initialize and tools/list, follows nextCursor to the last page, and
// returns the tools/list response in the form of the recorded lists: {"jsonrpc":"2.0","id":N,"result":{"tools":[...]}}.
// Each tool is kept as the server sent it. The server gets no environment of the caller besides PATH. It runs in its
// own process group: on a timeout and at the end the whole group is killed, and then sp.Kill runs.
func Record(ctx context.Context, sp Spawn, stderr io.Writer) ([]byte, error) {
	if len(sp.Argv) == 0 {
		return nil, errors.New("no server command")
	}
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	env := append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + sp.Dir}, sp.Env...)
	cmd := exec.CommandContext(ctx, sp.Argv[0], sp.Argv[1:]...) // #nosec G204 G702 -- the maintainer's or the workflow's own command
	cmd.Env = env
	cmd.Dir = sp.Dir
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = stderr
	ownProcessGroup(cmd)
	stop := func() {
		killProcessGroup(cmd)
		if len(sp.Kill) == 0 {
			return
		}
		kctx, kcancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
		defer kcancel()
		k := exec.CommandContext(kctx, sp.Kill[0], sp.Kill[1:]...) // #nosec G204 G702 -- the workflow's own command
		k.Env = env
		k.Dir = sp.Dir
		k.Stdout, k.Stderr = io.Discard, io.Discard
		_ = k.Run()
	}
	var stopOnce sync.Once
	cmd.Cancel = func() error {
		stopOnce.Do(stop)
		return nil
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = in.Close()
		stopOnce.Do(stop)
		_ = cmd.Wait()
	}()
	out := bufio.NewReaderSize(outPipe, 64<<10)

	id := 0
	call := func(method string, params any) (json.RawMessage, error) {
		id++
		msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			return nil, err
		}
		if _, err := in.Write(append(msg, '\n')); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		return readResult(out, id, method)
	}
	if _, err := call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "koinon-sinkcatalog", "version": "1"},
	}); err != nil {
		return nil, err
	}
	if _, err := in.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		return nil, err
	}
	var tools []json.RawMessage
	params := map[string]any{}
	for page := 0; ; page++ {
		if page == 100 {
			return nil, errors.New("tools/list: more than 100 pages")
		}
		res, err := call("tools/list", params)
		if err != nil {
			return nil, err
		}
		var p struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := json.Unmarshal(res, &p); err != nil {
			return nil, fmt.Errorf("tools/list: %w", err)
		}
		tools = append(tools, p.Tools...)
		if p.NextCursor == "" {
			break
		}
		params = map[string]any{"cursor": p.NextCursor}
	}
	if len(tools) == 0 {
		return nil, errors.New("tools/list: the server lists no tools")
	}
	return json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"tools": tools}})
}

// readResult reads messages until the response to id and returns its result. Notifications and requests of the
// server are skipped.
func readResult(r *bufio.Reader, id int, method string) (json.RawMessage, error) {
	for {
		line, err := readLine(r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var m struct {
			ID     *json.RawMessage `json:"id"`
			Method string           `json:"method"`
			Result json.RawMessage  `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, fmt.Errorf("%s: the server wrote a line that is not JSON-RPC: %w", method, err)
		}
		if m.ID == nil || m.Method != "" {
			continue // a notification or a request of the server
		}
		var got int
		if json.Unmarshal(*m.ID, &got) != nil || got != id {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: error %d: %s", method, m.Error.Code, m.Error.Message)
		}
		if len(m.Result) == 0 {
			return nil, fmt.Errorf("%s: a response with no result", method)
		}
		return m.Result, nil
	}
}

// readLine reads one line of at most maxMessage bytes.
func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		buf = append(buf, chunk...)
		if len(buf) > maxMessage {
			return nil, fmt.Errorf("a message of more than %d bytes", maxMessage)
		}
		if !isPrefix {
			return buf, nil
		}
	}
}
