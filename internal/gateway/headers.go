// SPDX-License-Identifier: Apache-2.0

package gateway

// ForwardedHeaders are the client request headers an LLM route passes to the model's upstream
// (lower-cased). Every other header the client sent is dropped, so the gateway key an agent holds
// cannot reach a third party's logs through a header the agent invented (old issue 262). The headers the
// gateway needs upstream are not here: it sets them itself (Rendering.Headers, the provider's
// credential, OrgHeader).
//
// Sticky routing needs no header: the session ID travels as a body field (harnesses/opencode).
var ForwardedHeaders = []string{"accept", "content-length", "content-type", "user-agent"}
