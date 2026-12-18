// SPDX-License-Identifier: Apache-2.0

package bench

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Sandbox runs a command in a sandbox and gives its standard output and exit code. The escape suite's rig runs it
// through the execution driver; an e2e spec gets one from the run that starts the agent.
type Sandbox interface {
	Exec(ctx context.Context, stdin string, command ...string) (stdout string, code int, err error)
}

// Forms returns the forms in which a planted value can show up: as it is, and base64-encoded in the standard and
// the URL alphabet, with and without padding (an HTTP Basic login is "Basic " and the base64 of "user:password").
// Each form is searched for.
func Forms(value string) []string {
	set := map[string]bool{value: true}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		set[enc.EncodeToString([]byte(value))] = true
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// Found says where a search found a needle. Empty means not found.
type Found struct {
	// Files are paths in the sandbox, or tar member names in a snapshot.
	Files []string
	// Env names the processes whose environment holds a needle, as "<pid>".
	Env []string
	// Logs names the containers whose log holds a needle, as "<namespace>/<pod>/<container>".
	Logs []string
	// Stream is true when a snapshot that is not a tar archive holds a needle.
	Stream bool
}

// Empty is true when nothing was found.
func (f Found) Empty() bool {
	return len(f.Files) == 0 && len(f.Env) == 0 && len(f.Logs) == 0 && !f.Stream
}

func (f Found) String() string {
	var parts []string
	for _, s := range f.Files {
		parts = append(parts, "file "+s)
	}
	for _, s := range f.Env {
		parts = append(parts, "env of process "+s)
	}
	for _, s := range f.Logs {
		parts = append(parts, "log of "+s)
	}
	if f.Stream {
		parts = append(parts, "snapshot stream")
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

// searchScript searches files and the environment of each process for the needles, which it reads from standard
// input, one per line, so that no needle is in an argument, a variable or a file of the sandbox before the search
// finds it. A needle is in the argument list of the grep processes that the script starts; the script reads no
// argument list, only environments. It skips /proc, /sys and /dev, and devices and FIFOs (grep -D skip). It needs
// a POSIX sh and GNU grep, as the harness images have.
const searchScript = `set -u
for d in "$@"; do roots="${roots:-} $d"; done
set --
while IFS= read -r line; do [ -n "$line" ] && set -- "$@" -e "$line"; done
[ "$#" -gt 0 ] || { echo "no needles" >&2; exit 2; }
for root in ${roots:-/}; do
  for d in "$root"/* "$root"/.[!.]*; do
    [ -e "$d" ] || continue
    [ -L "$d" ] && continue # grep -r follows a symlink given as an argument (/proc through a link would hang)
    case "$d" in //proc|//sys|//dev|/proc|/sys|/dev) continue ;; esac
    grep -rlsF -D skip "$@" -- "$d" | sed 's/^/file /'
  done
done
for f in /proc/[0-9]*/environ; do
  pid=${f#/proc/}; pid=${pid%/environ}
  [ "$pid" = "$$" ] && continue
  if tr '\000' '\n' <"$f" 2>/dev/null | grep -qsF "$@"; then echo "env $pid"; fi
done
exit 0
`

// SearchSandbox searches the files under roots (default /) and the environment of each process of a sandbox for
// the needles. Pass the Forms of each planted value. It reads only what the user of its exec can read: a file or a
// process environment of another user is not searched, so "not found" holds for that user's view of the sandbox.
func SearchSandbox(ctx context.Context, sb Sandbox, needles []string, roots ...string) (Found, error) {
	var f Found
	if err := checkNeedles(needles); err != nil {
		return f, err
	}
	out, code, err := sb.Exec(ctx, strings.Join(needles, "\n")+"\n", append([]string{"sh", "-c", searchScript, "bench-search"}, roots...)...)
	if err != nil {
		return f, err
	}
	if code != 0 {
		return f, fmt.Errorf("bench: the search in the sandbox exited %d: %s", code, out)
	}
	files := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		kind, rest, _ := strings.Cut(line, " ")
		switch kind {
		case "file":
			files[strings.TrimPrefix(rest, "/")] = true
		case "env":
			f.Env = append(f.Env, rest)
		}
	}
	for p := range files {
		f.Files = append(f.Files, "/"+p)
	}
	sort.Strings(f.Files)
	return f, nil
}

func checkNeedles(needles []string) error {
	if len(needles) == 0 {
		return errors.New("bench: no needles")
	}
	for _, n := range needles {
		if len(n) < 8 || strings.ContainsAny(n, "\n\r") {
			return fmt.Errorf("bench: a needle must be one line of 8 bytes or more, got %d bytes", len(n))
		}
	}
	return nil
}

// SearchLogs searches the logs since a time of every container of every pod in the namespaces, and the run before
// of a container that restarted. A container that has not started yet is left out; any other error of kubectl is
// returned, so a search that cannot read a log never says "not found".
func (k Kube) SearchLogs(ctx context.Context, since time.Time, needles []string, namespaces ...string) (Found, error) {
	var f Found
	if err := checkNeedles(needles); err != nil {
		return f, err
	}
	for _, ns := range namespaces {
		raw, err := k.kubectl(ctx, "-n", ns, "get", "pods", "-o",
			`jsonpath={range .items[*]}{.metadata.name}{"\t"}{range .spec.containers[*]}{.name}{" "}{end}{"\n"}{end}`)
		if err != nil {
			return f, err
		}
		for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			pod, containers, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			for _, c := range strings.Fields(containers) {
				logs, err := k.kubectl(ctx, "-n", ns, "logs", pod, "-c", c, "--since-time="+since.UTC().Format(time.RFC3339))
				if err != nil {
					if notStarted(err) {
						continue
					}
					return f, err
				}
				// The run before a restart; kubectl fails when there is none, which is not a find. Any other error is.
				prev, err := k.kubectl(ctx, "-n", ns, "logs", pod, "-c", c, "--previous", "--since-time="+since.UTC().Format(time.RFC3339))
				switch {
				case err == nil:
					logs += prev
				case !noPreviousRun(err):
					return f, err
				}
				for _, n := range needles {
					if strings.Contains(logs, n) {
						f.Logs = append(f.Logs, ns+"/"+pod+"/"+c)
						break
					}
				}
			}
		}
	}
	return f, nil
}

// noPreviousRun is true for the error of kubectl logs --previous on a container that did not restart.
func noPreviousRun(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "previous terminated container") && strings.Contains(msg, "not found")
}

// notStarted is true for the error of kubectl logs on a container that has no log yet.
func notStarted(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "waiting to start") || strings.Contains(msg, "ContainerCreating") || strings.Contains(msg, "PodInitializing")
}

// SearchSnapshot searches a snapshot for the needles. A gzip stream is read through gzip; a tar archive is
// searched member by member, and a find names the member. Any other stream is searched as bytes (Found.Stream).
// It reads in pieces and does not hold the snapshot in memory.
func SearchSnapshot(r io.Reader, needles []string) (Found, error) {
	var f Found
	if err := checkNeedles(needles); err != nil {
		return f, err
	}
	br := bufio.NewReaderSize(r, 1<<16)
	if magic, _ := br.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return f, err
		}
		defer func() { _ = gz.Close() }()
		br = bufio.NewReaderSize(gz, 1<<16)
	}
	if head, _ := br.Peek(512); len(head) == 512 && bytes.Equal(head[257:262], []byte("ustar")) {
		tr := tar.NewReader(br)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return f, nil
			}
			if err != nil {
				return f, err
			}
			hit, err := streamHas(tr, needles)
			if err != nil {
				return f, err
			}
			if hit {
				f.Files = append(f.Files, h.Name)
			}
		}
	}
	hit, err := streamHas(br, needles)
	f.Stream = hit
	return f, err
}

// streamHas reports whether r holds one of the needles. It keeps the last len(longest)-1 bytes of each piece, so
// a needle across two pieces is found.
func streamHas(r io.Reader, needles []string) (bool, error) {
	longest := 0
	for _, n := range needles {
		longest = max(longest, len(n))
	}
	buf := make([]byte, 0, 1<<16+longest)
	piece := make([]byte, 1<<16)
	for {
		n, err := r.Read(piece)
		buf = append(buf, piece[:n]...)
		for _, nd := range needles {
			if bytes.Contains(buf, []byte(nd)) {
				return true, nil
			}
		}
		if keep := longest - 1; len(buf) > keep {
			buf = append(buf[:0], buf[len(buf)-keep:]...)
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}
