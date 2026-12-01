// SPDX-License-Identifier: Apache-2.0

package drill

import (
	"fmt"
	"regexp"
	"strings"
)

// The backup and restore guide (test/e2e/commands/backup-restore.e1) takes the namespace and the release
// as the variables NS and REL (each block defaults them to koinon). The drill runs the blocks as written,
// with NS and REL set to the install under test, so the guide stays tested.

// GuideEnv is the environment that points a guide block at the install in ns with the given release.
// Release must contain "koinon" (Topology.Validate): the chart then names its objects <release>-api and so on.
func GuideEnv(ns, release string) ([]string, error) {
	if err := CheckNamespace(ns); err != nil {
		return nil, err
	}
	if !strings.Contains(release, "koinon") {
		return nil, fmt.Errorf("release %q must contain \"koinon\"", release)
	}
	return []string{"NS=" + ns, "REL=" + release}, nil
}

// GuideSourceEnv is GuideEnv for a block that also reads a live source install (pipe-db, pipe-keys): it adds
// SRC_NS and SRC_REL. The source's namespace needs the drill prefix too, so a block cannot read a real install.
func GuideSourceEnv(ns, release, srcNS, srcRelease string) ([]string, error) {
	env, err := GuideEnv(ns, release)
	if err != nil {
		return nil, err
	}
	if err := CheckNamespace(srcNS); err != nil {
		return nil, err
	}
	if srcNS == ns {
		return nil, fmt.Errorf("the source namespace %q is the target's: the pipe would wipe it before reading it", srcNS)
	}
	if !strings.Contains(srcRelease, "koinon") {
		return nil, fmt.Errorf("source release %q must contain \"koinon\"", srcRelease)
	}
	return append(env, "SRC_NS="+srcNS, "SRC_REL="+srcRelease), nil
}

// SourceContextEnv is SRC_CONTEXT for a pipe block whose source install is on another cluster than the target's
// (Agent Substrate holds one Koinon install per cluster, #1558). The block reads the source with --context
// "$SRC_CONTEXT". Nothing when the source shares the target's cluster, so a one-cluster topology runs the blocks as before.
func SourceContextEnv(targetContext, srcContext string) []string {
	if srcContext == "" || srcContext == targetContext {
		return nil
	}
	return []string{"SRC_CONTEXT=" + srcContext}
}

var hardcodedRE = []*regexp.Regexp{
	regexp.MustCompile(`(^|\s)-n koinon(\s|$)`),
	regexp.MustCompile(`\b(deploy|deployment)/koinon-(api|reconciler|agentd|gateway|pg|kek)\b`),
	regexp.MustCompile(`(^|[\s,'"])cnpg\.io/cluster=koinon-pg\b`),
	regexp.MustCompile(`(^|[\s,'"])app\.kubernetes\.io/instance=koinon([,'"\s]|$)`),
	regexp.MustCompile(`\bsecrets? koinon-(api|reconciler|agentd|gateway|pg|kek)\b`),
	regexp.MustCompile(`\b(svc|service|secret|statefulset|job|pod)/koinon(-(api|reconciler|agentd|gateway|pg|kek)\b|\s|$)`),
}

// Hardcoded reports a name of the guide's default install written literally in text instead of through
// $NS and $REL, so a new guide command that ignores the variables cannot run against the wrong install.
func Hardcoded(text string) error {
	for _, re := range hardcodedRE {
		if m := re.FindString(text); m != "" {
			return fmt.Errorf("the guide block names the default install literally (%q); use $NS and $REL", strings.TrimSpace(m))
		}
	}
	return nil
}

var secretNameRE = regexp.MustCompile(`(?m)^(  name: )(\S+)$`)

// RenameKEKSecret changes the name of the Secret in a `koinon-api keys export` manifest from -> to.
// The export names the Secret after the source release (<release>-kek); the target install, in
// the same cluster, has another release and so another Secret name. A real restore into a fresh
// namespace uses the same release name, so the guide has no such step; the drill needs it only
// because source and target share a cluster (and so its cluster-scoped chart objects).
func RenameKEKSecret(manifest, from, to string) (string, error) {
	return renameSecret(manifest, from, to, "the KEK export")
}

// RenameGatewayKeySecret does the same for the gateway recipient key backup of `backup-gateway-key`
// (<release>-gateway-recipient-key). restore-gateway-key refuses a file whose Secret is not the target's.
func RenameGatewayKeySecret(manifest, from, to string) (string, error) {
	return renameSecret(manifest, from, to, "the gateway key backup")
}

func renameSecret(manifest, from, to, what string) (string, error) {
	found := 0
	out := secretNameRE.ReplaceAllStringFunc(manifest, func(line string) string {
		m := secretNameRE.FindStringSubmatch(line)
		if m[2] == from {
			found++
			return m[1] + to
		}
		return line
	})
	if found != 1 {
		return "", fmt.Errorf("%s names the Secret %q %d times, want exactly once", what, from, found)
	}
	return out, nil
}
