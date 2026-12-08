// SPDX-License-Identifier: Apache-2.0

package gatewaytest

// The behaviour suite (ADR 0097 decision 4, step 1) states what Koinon needs from a gateway, through
// [Env] and [Gateway] and what a client sees, never through a gateway's configuration. One seam
// carries what a client cannot see: [Gateway.Usage], the usage record the spend ledger reads
// (gateway.UsageRecord, ADR 0097 decision 3).
