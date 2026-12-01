// SPDX-License-Identifier: Apache-2.0

package preflight

var (
	ImageTag           = imageTag
	CheckNetworkPolicy = (*Checker).checkNetworkPolicy
	CheckCNPG          = (*Checker).checkCNPG
	CheckGatewayClass  = (*Checker).checkGatewayClass
)
