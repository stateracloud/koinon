// SPDX-License-Identifier: Apache-2.0

package egress

// CATransports is the number of CA bundle transports that the gateway keeps.
func CATransports(g *Gateway) int {
	g.caMu.Lock()
	defer g.caMu.Unlock()
	return len(g.caCache)
}
