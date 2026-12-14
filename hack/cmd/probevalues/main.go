// SPDX-License-Identifier: Apache-2.0

// Command probevalues prints the readiness probe of koinon-gateway that the State freshness lease relies on
// (staterev, ADR 0132 decision 6), as "periodSeconds timeoutSeconds failureThreshold". The chart check
// hack/chart-check.d/62-gateway-probes.sh compares the readinessProbe of both gateway Deployments with it (#1885).
package main

import (
	"fmt"
	"time"

	"github.com/stateracloud/koinon/internal/gateway/staterev"
)

func main() {
	fmt.Println(int(staterev.ReadinessProbePeriod/time.Second), int(staterev.ReadinessProbeTimeout/time.Second), staterev.ReadinessProbeFailures)
}
