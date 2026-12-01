// SPDX-License-Identifier: Apache-2.0

package drill

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The network enforcement modes of a sandbox's evidence (ADR 0045). The Substrate driver keeps no network policy on an
// actor (egress is the gateway's, by the actor's identity, ADR 0120), so a run on Substrate reports unknown: no mode was
// observed. A mode that was observed must be enforce. audit and none are what ADR 0045 forbids.
const (
	enforceMode = "enforce"
	unknownMode = "unknown"
)

var enforcementRE = regexp.MustCompile(`\bEnforcement:(\S*)`)

// ParseExportEnforcement reads the sandbox enforcement mode out of the line `koinon-api run-evidence
// export` prints (internal/runevidence.Summary, "exported {... Enforcement:enforce ...} to DIR"). The
// drill reads the evidence through that command, the path the product and the lab use (#926), so a
// change in how the mode is recorded or exported shows here. An output without the field is an error,
// not "unknown": the drill must not read a silent export as a pass.
func ParseExportEnforcement(out string) (string, error) {
	m := enforcementRE.FindStringSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("the export output names no Enforcement field: %q", out)
	}
	if m[1] == "" {
		return "", fmt.Errorf("the export output has an empty Enforcement field: %q", out)
	}
	return m[1], nil
}

// VerifyEnforcement is the verdict of the drill's enforcement check: the restored copy has at least one run, and the
// evidence of every run exports and reports no weaker mode than enforce. modes maps a run ID to the mode its evidence
// export reported. enforce passes. unknown passes too, because Substrate observes no per-sandbox mode (see above); the
// network boundary of a Substrate actor is the escape suite's to prove. audit, none and any other value fail, and zero
// runs fail; the message names every run that is not accepted.
func VerifyEnforcement(modes map[string]string) error {
	if len(modes) == 0 {
		return fmt.Errorf("the restored copy has no run, so no sandbox enforcement was read")
	}
	var bad []string
	for id, m := range modes {
		if m != enforceMode && m != unknownMode {
			bad = append(bad, fmt.Sprintf("run %s reports %q", id, m))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("sandbox enforcement is weaker than %q on a run (ADR 0045): %s", enforceMode, strings.Join(bad, "; "))
	}
	return nil
}
