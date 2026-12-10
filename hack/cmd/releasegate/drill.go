// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// restoreDrill: every tag, rc or final, needs a green drill on kind for its own commit (ADR 0109 decision
// 2, #1039). The `drill` job of e2e-kind.yml (nightly, on a tag push, or a dispatch) uploads the artifact
// `drill-logs` with drill-result.json in it; the newest artifact for this commit whose result says commit
// == SHA, profile kind, verdict pass, every required check passing and the browser sign-in on is the
// evidence. The artifact must come from a run of the tag itself (the tag push, or a dispatch on the tag
// ref: head_branch is the tag). Only that CI artifact is read, never a release asset or a result someone
// uploaded. Known gaps (ADR 0109 decision 3) do not turn the verdict of an rc red; they are printed. A final
// tag allows none. Everything that cannot be read fails closed.
func (g *gate) restoreDrill() error {
	limit, err := g.limit("DRILL_ARTIFACT_LIMIT")
	if err != nil {
		return err
	}
	switch g.kindDrill(limit) {
	case 0:
	case 1:
		g.failed = true
	default:
		g.failLine("restore drill: an API call failed")
	}
	return nil
}

// kindDrill is 0 when a green kind drill result for SHA is among the drill-logs artifacts (a final tag
// also allows no known gap), 1 when none is, 2 when an API call or a local write failed.
func (g *gate) kindDrill(limit int) int {
	final := !strings.Contains(g.tag, "-rc.")
	dir, err := os.MkdirTemp("", "release-gate-drill.")
	if err != nil {
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ids, err := g.drillArtifacts(limit)
	if err != nil {
		return 2
	}
	why := ""
	for _, id := range ids {
		zipPath := filepath.Join(dir, "a.zip")
		if err := g.download("repos/"+g.repo+"/actions/artifacts/"+id+"/zip", zipPath); err != nil {
			why = "artifact " + id + " could not be downloaded"
			continue
		}
		result, ok := drillResultFromZip(zipPath)
		if !ok {
			why = "artifact " + id + " has no drill-result.json (the suite did not finish)"
			continue
		}
		msg, green := drillVerdict(result, g.sha, final)
		if green {
			g.okf("kind restore drill (artifact %s; %s)", id, msg)
			// The release workflow attaches the evidence it just judged to the release (#928).
			if out := g.getenv("DRILL_RESULT_OUT"); out != "" {
				if err := os.WriteFile(out, result, 0o644); err != nil { //nolint:gosec // the caller's path; the release attaches it
					return 2
				}
			}
			return 0
		}
		why = "artifact " + id + ": " + msg
	}
	if len(ids) == 0 {
		g.failLine("restore drill on kind: no drill-logs artifact for %s among the newest %d; run the e2e-kind workflow with suite=drill on the ref %s (the drill of a tag push takes about half an hour: re-run the release gate job once it is green, or dispatch the drill on the tag ref; a dispatch on a branch or with -f commit is not found)", g.sha, limit, g.tag)
	} else {
		g.failLine("restore drill on kind: no green result for %s (last: %s)", g.sha, why)
	}
	return 1
}

// drillArtifacts are the ids of the drill-logs artifacts, newest first, that are not expired and come from
// a run of this tag on this commit in this repository (not a fork).
func (g *gate) drillArtifacts(limit int) ([]string, error) {
	doc, err := g.ghOne(fmt.Sprintf("repos/%s/actions/artifacts?name=drill-logs&per_page=%d", g.repo, limit))
	if err != nil {
		return nil, err
	}
	arts, err := each(doc, "artifacts", false)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, a := range arts {
		exp, err := field(a, "expired")
		if err != nil {
			return nil, err
		}
		if truthy(exp) {
			continue
		}
		wr, err := field(a, "workflow_run")
		if err != nil {
			return nil, err
		}
		hs, err1 := field(wr, "head_sha")
		hb, err2 := field(wr, "head_branch")
		hr, err3 := field(wr, "head_repository_id")
		rr, err4 := field(wr, "repository_id")
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return nil, err
		}
		if hs != g.sha || hb != g.tag || !jsonEqual(hr, rr) {
			continue
		}
		id, _ := field(a, "id")
		ids = append(ids, raw(id))
	}
	return ids, nil
}

// jsonEqual is jq's `==` for two decoded values.
func jsonEqual(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok && bok {
		af, err1 := an.Float64()
		bf, err2 := bn.Float64()
		return err1 == nil && err2 == nil && af == bf
	}
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(ja, jb)
}

// download writes the body of a gh api call to path; gh's stderr is dropped (an artifact that is gone is
// reported by the caller).
func (g *gate) download(apiPath, path string) error {
	f, err := os.Create(path) //nolint:gosec // a file in the gate's own temporary directory
	if err != nil {
		return err
	}
	_, err = g.run(g.ctx, cmdSpec{name: "gh", args: []string{"api", apiPath}, out: f})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// drillResultFromZip is every file of the zip whose path ends in drill-result.json, one after the other
// (`unzip -p a.zip '*drill-result.json'`); false when the zip cannot be read or has none.
func drillResultFromZip(path string) ([]byte, bool) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = zr.Close() }()
	var out []byte
	found := false
	for _, f := range zr.File {
		if !strings.HasSuffix(f.Name, "drill-result.json") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, false
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, false
		}
		out = append(out, b...)
		found = true
	}
	return out, found
}

// drillVerdict judges one drill-result.json for commit. Green: true and "known gaps: <issue name, ...>"
// ("known gaps: none" when there is none). Not green: false and why. A result with no check, or with a check that is neither pass
// nor known-gap, is never green, whatever its verdict field says. For a final tag a known gap is red. A
// file that is not JSON, or whose members have the wrong types, is "unreadable drill-result.json".
func drillVerdict(file []byte, commit string, final bool) (string, bool) {
	docs, err := decodeStream(file)
	if err != nil {
		return "unreadable drill-result.json", false
	}
	if len(docs) != 1 {
		return "not exactly one result in the file", false
	}
	msg, green, err := verdictOf(docs[0], commit, final)
	if err != nil || strings.Contains(msg, "\n") {
		return "unreadable drill-result.json", false
	}
	return msg, green
}

var errType = errors.New("wrong type")

func verdictOf(v any, commit string, final bool) (string, bool, error) {
	r, ok := v.(map[string]any)
	if !ok {
		return "not a drill-result.json object", false, nil
	}
	if r["commit"] != commit {
		return fmt.Sprintf("it is for commit %s, not %s", interp(alt(r["commit"], "none")), commit), false, nil
	}
	profile, err := field(r["topology"], "profile")
	if err != nil {
		return "", false, err
	}
	if profile != "kind" {
		return fmt.Sprintf("its profile is %s, not kind", interp(alt(profile, "none"))), false, nil
	}
	if r["verdict"] != "pass" {
		return fmt.Sprintf("its verdict is %s", interp(alt(r["verdict"], "none"))), false, nil
	}
	checks, ok := alt(r["checks"], []any{}).([]any)
	if !ok {
		return "", false, errType // a non-array `checks` (the bash form gave it jq's length and map semantics)
	}
	if len(checks) == 0 {
		return "it has no check", false, nil
	}
	type check struct {
		name, verdict, issue any
	}
	cs := make([]check, 0, len(checks))
	for _, c := range checks {
		if c != nil {
			if _, ok := c.(map[string]any); !ok {
				return "", false, errType
			}
		}
		n, _ := field(c, "name")
		vd, _ := field(c, "verdict")
		is, _ := field(c, "issue")
		cs = append(cs, check{n, vd, is})
	}
	for _, c := range cs {
		if c.verdict != "pass" && c.verdict != "known-gap" {
			return "a check is neither pass nor known-gap", false, nil
		}
	}
	var missing []string
	for _, n := range drillRequiredChecks {
		named, passed := 0, 0
		for _, c := range cs {
			if c.name == n {
				named++
				if c.verdict == "pass" {
					passed++
				}
			}
		}
		if named != 1 || passed != 1 {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return "required checks not passing exactly once: " + strings.Join(missing, ", "), false, nil
	}
	browser, err := field(r["topology"], "browserSignin")
	if err != nil {
		return "", false, err
	}
	if browser != true {
		return "its topology has no browserSignin", false, nil
	}
	if final {
		var gaps []string
		for _, c := range cs {
			if c.verdict != "known-gap" {
				continue
			}
			issue, ok := alt(c.issue, "?").(string)
			if !ok {
				return "", false, errType
			}
			s, err := plusName(issue+" ", c.name)
			if err != nil {
				return "", false, err
			}
			gaps = append(gaps, s)
		}
		if len(gaps) > 0 {
			return "a final tag allows no known gap: " + strings.Join(gaps, ", "), false, nil
		}
	}
	kg, _ := each(r["knownGaps"], "", true)
	var known []string
	for _, k := range kg {
		if k != nil {
			if _, ok := k.(map[string]any); !ok {
				return "", false, errType
			}
		}
		issue, _ := field(k, "issue")
		name, _ := field(k, "name")
		s, err := plusName(interp(issue)+" ", name)
		if err != nil {
			return "", false, err
		}
		known = append(known, s)
	}
	if len(known) == 0 {
		return "known gaps: none", true, nil
	}
	return "known gaps: " + strings.Join(known, ", "), true, nil
}

// plusName is jq's `s + .name`: null adds nothing, a string is appended, anything else is an error.
func plusName(s string, name any) (string, error) {
	switch n := name.(type) {
	case nil:
		return s, nil
	case string:
		return s + n, nil
	}
	return "", errType
}
