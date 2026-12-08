// SPDX-License-Identifier: Apache-2.0

package gatewaytest

// RegisterModel adds the model cases of the behaviour suite for a gateway that serves the model path
// alone and does not translate between formats (ADR 0069): the Messages cases and the usage
// contract and the budget stop, judged on the record the spend ledger reads (Gateway.Usage). The MCP
// and guard cases are in [RegisterMCP]: they need the other half.
func RegisterModel(env Env) {
	anthropicSpec(env)
	usageSpec(env)
	budgetOvershootSpec(env)
}
