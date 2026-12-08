// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// MainTags returns the tags of the list that a tracked file of ref names, as whole words. It runs
// one `git grep -F -w -o` over the tree of ref in the checkout dir. A false match (the tag text in
// an unrelated file) only keeps a version, so the check errs on the safe side.
func MainTags(ctx context.Context, dir, ref string, tags []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(tags) == 0 {
		return out, nil
	}
	f, err := os.CreateTemp("", "ghcrprune-tags-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.WriteString(strings.Join(tags, "\n") + "\n"); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "grep", "--no-color", "-I", "-h", "-o", "-w", "-F",
		"-f", filepath.Clean(f.Name()), ref, "--") // #nosec G204 -- fixed binary; dir and ref are flags
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && stderr.Len() == 0 {
			return out, nil // no match
		}
		return nil, fmt.Errorf("git grep in %s at %s: %w: %s", dir, ref, err, strings.TrimSpace(stderr.String()))
	}
	want := map[string]bool{}
	for _, t := range tags {
		want[t] = true
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		// With a tree-ish, -h still leaves the "<ref>:" prefix on some git versions.
		line = strings.TrimPrefix(strings.TrimSpace(line), ref+":")
		if want[line] {
			out[line] = true
		}
	}
	return out, nil
}
