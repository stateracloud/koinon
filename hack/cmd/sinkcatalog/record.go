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
	"time"
)

// recordTimeout bounds one recording: the start of the server, initialize and every page of tools/list.
const recordTimeout = 2 * time.Minute

// maxMessage is the largest JSON-RPC message the recorder reads from a server.
const maxMessage = 8 << 20

// Record starts an MCP server over stdio (argv, with env added to a minimal environment), sends initialize and
// tools/list, follows nextCursor to the last page, and returns the tools/list response in the form of the recorded
// lists: {"jsonrpc":"2.0","id":N,"result":{"tools":[...]}}. Each tool is kept as the server sent it. The server
// runs in home, its HOME and working directory, and gets no environment of the caller besides PATH: no token of
// the job reaches it.
func Record(ctx context.Context, argv []string, env []string, home string, stderr io.Writer) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("no server command")
	}
	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 G702 -- the maintainer's or the workflow's own command
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, env...)
	cmd.Dir = home
	cmd.WaitDelay = 5 * time.Second
	cmd.Stderr = stderr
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
		_ = cmd.Process.Kill()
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
