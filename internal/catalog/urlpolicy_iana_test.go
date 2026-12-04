// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
)

// The URL policy refuses every entry of the IANA IPv4 and IPv6 special-purpose address registries that
// the registry marks "Globally Reachable = False". The cases below take the first and the last address
// of a range, the address just outside it, and the IPv4-mapped IPv6 form of the IPv4 ranges. Every
// expected value is a literal from the registry.

const notGlobal = "a special-purpose address that is not globally reachable"

type ianaCase struct{ name, host string }

func ianaPolicy(allowed ...string) catalog.URLPolicy {
	return catalog.URLPolicy{
		Namespace:    "koinon",
		AllowedHosts: allowed,
		Resolver: func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("no such host")
		},
	}
}

// checkIANAHosts runs Check on each host. An empty want means the host is allowed; else Check must
// refuse it with an InvalidError that holds want.
func checkIANAHosts(t *testing.T, p catalog.URLPolicy, cases []ianaCase, want string) {
	t.Helper()
	for _, c := range cases {
		host := c.host
		t.Run(c.name+" "+host, func(t *testing.T) {
			g := gomega.NewWithT(t)
			err := p.Check(context.Background(), "http://"+host+"/v1")
			if want == "" {
				g.Expect(err).NotTo(gomega.HaveOccurred())
				return
			}
			var inv *catalog.InvalidError
			g.Expect(errors.As(err, &inv)).To(gomega.BeTrue(), "error %v", err)
			g.Expect(err.Error()).To(gomega.ContainSubstring(want))
		})
	}
}

// TestURLPolicyRefusesNonGlobalIPv4 refuses the first and last address of each IPv4 registry entry that is
// not globally reachable outside the older rules.
func TestURLPolicyRefusesNonGlobalIPv4(t *testing.T) {
	cases := []ianaCase{
		{"IETF protocol assignments 192.0.0.0/24 first", "192.0.0.0"},
		{"IETF protocol assignments 192.0.0.0/24 last", "192.0.0.255"},
		{"IPv4 service continuity 192.0.0.0/29 last", "192.0.0.7"},
		{"IPv4 dummy address 192.0.0.8/32", "192.0.0.8"},
		{"192.0.0.0/24 just after the global 192.0.0.10/32", "192.0.0.11"},
		{"NAT64/DNS64 discovery 192.0.0.170/32", "192.0.0.170"},
		{"NAT64/DNS64 discovery 192.0.0.171/32", "192.0.0.171"},
		{"TEST-NET-1 192.0.2.0/24 first", "192.0.2.0"},
		{"TEST-NET-1 192.0.2.0/24 last", "192.0.2.255"},
		{"deprecated 6to4 relay anycast 192.88.99.0/24 first", "192.88.99.0"},
		{"6a44 relay anycast 192.88.99.2/32", "192.88.99.2"},
		{"deprecated 6to4 relay anycast 192.88.99.0/24 last", "192.88.99.255"},
		{"benchmarking 198.18.0.0/15 first", "198.18.0.0"},
		{"benchmarking 198.18.0.0/15 last", "198.19.255.255"},
		{"TEST-NET-2 198.51.100.0/24 first", "198.51.100.0"},
		{"TEST-NET-2 198.51.100.0/24 last", "198.51.100.255"},
		{"TEST-NET-3 203.0.113.0/24 first", "203.0.113.0"},
		{"TEST-NET-3 203.0.113.0/24 last", "203.0.113.255"},
		{"reserved 240.0.0.0/4 first", "240.0.0.0"},
		{"reserved 240.0.0.0/4, the address before broadcast", "255.255.255.254"},
		{"limited broadcast 255.255.255.255/32", "255.255.255.255"},
		{"reserved 240.0.0.0/4 first as one number", "4026531840"},
		{"limited broadcast as one hex number", "0xffffffff"},
		{"benchmarking as two numbers, 198.1245184 is 198.19.0.0", "198.1245184"},
		{"IPv4-mapped IPv6 of 192.0.0.0/24 first", "[::ffff:192.0.0.0]"},
		{"IPv4-mapped IPv6 of TEST-NET-1 last", "[::ffff:192.0.2.255]"},
		{"IPv4-mapped IPv6 of 192.88.99.0/24 first", "[::ffff:192.88.99.0]"},
		{"IPv4-mapped IPv6 of benchmarking first", "[::ffff:198.18.0.0]"},
		{"IPv4-mapped IPv6 of benchmarking last", "[::ffff:198.19.255.255]"},
		{"IPv4-mapped IPv6 of TEST-NET-2 first", "[::ffff:198.51.100.0]"},
		{"IPv4-mapped IPv6 of TEST-NET-3 last", "[::ffff:203.0.113.255]"},
		{"IPv4-mapped IPv6 of 240.0.0.0/4 first", "[::ffff:240.0.0.0]"},
		{"IPv4-mapped IPv6 of limited broadcast", "[::ffff:255.255.255.255]"},
		{"IPv4-mapped IPv6 in hex of benchmarking first", "[::ffff:c612:0]"},
	}
	checkIANAHosts(t, ianaPolicy(), cases, notGlobal)
}

// TestURLPolicyRefusesNonGlobalIPv6 refuses the first and last address of each IPv6 registry entry that is
// not globally reachable outside the older rules, and the deprecated site-local range.
func TestURLPolicyRefusesNonGlobalIPv6(t *testing.T) {
	cases := []ianaCase{
		{"discard-only 100::/64 first", "[100::]"},
		{"discard-only 100::/64 last", "[100::ffff:ffff:ffff:ffff]"},
		{"dummy IPv6 prefix 100:0:0:1::/64 first", "[100:0:0:1::]"},
		{"dummy IPv6 prefix 100:0:0:1::/64 last", "[100::1:ffff:ffff:ffff:ffff]"},
		{"IETF protocol assignments 2001::/23 first, Teredo first", "[2001::]"},
		{"Teredo 2001::/32 last", "[2001:0:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"Teredo with an embedded 127.0.0.1", "[2001:0:4136:e378:8000:63bf:80ff:fffe]"},
		{"2001::/23 just before the global PCP anycast 2001:1::1/128", "[2001:1::]"},
		{"2001::/23 just after the global DNS-SD anycast 2001:1::3/128", "[2001:1::4]"},
		{"benchmarking 2001:2::/48 first", "[2001:2::]"},
		{"benchmarking 2001:2::/48 last", "[2001:2:0:ffff:ffff:ffff:ffff:ffff]"},
		{"deprecated ORCHID 2001:10::/28 first", "[2001:10::]"},
		{"2001::/23 last", "[2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"documentation 2001:db8::/32 first", "[2001:db8::]"},
		{"documentation 2001:db8::/32 last", "[2001:db8:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"documentation 3fff::/20 first", "[3fff::]"},
		{"documentation 3fff::/20 last", "[3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"SRv6 SIDs 5f00::/16 first", "[5f00::]"},
		{"SRv6 SIDs 5f00::/16 last", "[5f00:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"deprecated site-local fec0::/10 first", "[fec0::]"},
		{"deprecated site-local fec0::/10 last", "[feff:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
	}
	checkIANAHosts(t, ianaPolicy(), cases, notGlobal)
}

// TestURLPolicyAllowsGlobalNeighbours allows the address just outside each new range, and the entries
// that the registry marks globally reachable inside a range that is not (the more specific entry wins).
func TestURLPolicyAllowsGlobalNeighbours(t *testing.T) {
	cases := []ianaCase{
		{"before 192.0.0.0/24", "191.255.255.255"},
		{"PCP anycast 192.0.0.9/32, global in 192.0.0.0/24", "192.0.0.9"},
		{"TURN anycast 192.0.0.10/32, global in 192.0.0.0/24", "192.0.0.10"},
		{"after 192.0.0.0/24", "192.0.1.0"},
		{"before TEST-NET-1", "192.0.1.255"},
		{"after TEST-NET-1", "192.0.3.0"},
		{"before 192.88.99.0/24", "192.88.98.255"},
		{"after 192.88.99.0/24", "192.88.100.0"},
		{"before benchmarking", "198.17.255.255"},
		{"after benchmarking", "198.20.0.0"},
		{"before TEST-NET-2", "198.51.99.255"},
		{"after TEST-NET-2", "198.51.101.0"},
		{"before TEST-NET-3", "203.0.112.255"},
		{"after TEST-NET-3", "203.0.114.0"},
		{"IPv4-mapped IPv6 of PCP anycast", "[::ffff:192.0.0.9]"},
		{"IPv4-mapped IPv6 after benchmarking", "[::ffff:198.20.0.0]"},
		{"IPv4-mapped IPv6 before TEST-NET-3", "[::ffff:203.0.112.255]"},
		{"before 100::/64", "[ff:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"after 100:0:0:1::/64", "[100:0:0:2::]"},
		{"before 2001::/23", "[2000:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"PCP anycast 2001:1::1/128, global in 2001::/23", "[2001:1::1]"},
		{"DNS-SD anycast 2001:1::3/128, global in 2001::/23", "[2001:1::3]"},
		{"AMT 2001:3::/32, global in 2001::/23", "[2001:3::1]"},
		{"ORCHIDv2 2001:20::/28, global in 2001::/23", "[2001:20::1]"},
		{"after 2001::/23", "[2001:200::]"},
		{"before 2001:db8::/32", "[2001:db7:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"after 2001:db8::/32", "[2001:db9::]"},
		{"before 3fff::/20", "[3ffe:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"after 3fff::/20", "[3fff:1000::]"},
		{"before 5f00::/16", "[5eff:ffff:ffff:ffff:ffff:ffff:ffff:ffff]"},
		{"after 5f00::/16", "[5f01::]"},
	}
	checkIANAHosts(t, ianaPolicy(), cases, "")
}

// TestURLPolicyNonGlobalByName refuses a name that resolves into a new range, and the allow list of
// internal hosts still wins over the registry.
func TestURLPolicyNonGlobalByName(t *testing.T) {
	g := gomega.NewWithT(t)
	resolveTo := func(a string) func(context.Context, string) ([]netip.Addr, error) {
		return func(context.Context, string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr(a)}, nil }
	}
	p := ianaPolicy()
	p.Resolver = resolveTo("198.18.0.1")
	err := p.Check(context.Background(), "https://bench.example.com/v1")
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(notGlobal + " (Benchmarking, RFC 2544)")))

	p.Resolver = resolveTo("2001:db8::1")
	err = p.CheckSandbox(context.Background(), "https://docs.example.com/v1")
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(notGlobal)))

	p = ianaPolicy("198.18.0.0/15", "2001:db8::/32", "240.0.0.1")
	checkIANAHosts(t, p, []ianaCase{
		{"allowed CIDR, benchmarking", "198.18.0.1"},
		{"allowed CIDR, documentation", "[2001:db8::1]"},
		{"allowed IP, reserved", "240.0.0.1"},
	}, "")
}

// TestURLPolicyRefusesIPv4Translated refuses the IPv4-translated form (::ffff:0:0:0/96, RFC 2765)
// outright: a dial reaches a translator, not the IPv4 host it names.
func TestURLPolicyRefusesIPv4Translated(t *testing.T) {
	checkIANAHosts(t, ianaPolicy(), []ianaCase{
		{"IPv4-translated first", "[::ffff:0:0:0]"},
		{"IPv4-translated of 8.8.8.8", "[::ffff:0:808:808]"},
		{"IPv4-translated last", "[::ffff:0:ffff:ffff]"},
	}, "a loopback, link-local, private, shared or metadata address")
	checkIANAHosts(t, ianaPolicy(), []ianaCase{
		{"before IPv4-translated", "[::fffe:ffff:ffff:ffff]"},
		{"after IPv4-translated", "[::ffff:1:0:0]"},
	}, "")
}

// zonedHosts are IPv6 literals with a zone: forms of the older rules and of the registry rows. A
// prefix never contains a zoned address, so the zone rule is what refuses them.
var zonedHosts = []ianaCase{
	{"NAT64 with a zone", "[64:ff9b::a00:1%25x]"},
	{"loopback with a zone", "[::1%25x]"},
	{"link-local with a zone", "[fe80::1%25eth0]"},
	{"unique-local with a zone", "[fd00::1%25x]"},
	{"documentation with a zone", "[2001:db8::1%25x]"},
	{"SRv6 SIDs with a zone", "[5f00::1%25x]"},
	{"site-local with a zone", "[fec0::1%25x]"},
	{"Teredo with a zone", "[2001::1%25x]"},
	{"global with a zone", "[2606:4700:4700::1111%25x]"},
}

// TestURLPolicyRefusesZones refuses an IPv6 literal with a zone in Check, also when the allow list
// holds the address, and in DialContext before it dials.
func TestURLPolicyRefusesZones(t *testing.T) {
	const want = "an IPv6 zone is not allowed"
	checkIANAHosts(t, ianaPolicy(), zonedHosts, want)
	checkIANAHosts(t, ianaPolicy("64:ff9b::/96", "fe80::/10"), zonedHosts[:3], want)
	dial := ianaPolicy().DialContext(&net.Dialer{Timeout: 100 * time.Millisecond})
	for _, c := range zonedHosts {
		addr := strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(c.host, "%25", "%"), "["), "]")
		t.Run("dial "+c.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			conn, err := dial(context.Background(), "tcp", net.JoinHostPort(addr, "443"))
			if conn != nil {
				_ = conn.Close()
			}
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(want)))
		})
	}
}

// TestURLPolicyResolvedZoneIsJudged judges a resolved address without its zone, so a zone does not take
// it out of a refused prefix.
func TestURLPolicyResolvedZoneIsJudged(t *testing.T) {
	for _, a := range []string{"64:ff9b::a00:1%x", "2001:db8::1%x", "fec0::1%x"} {
		t.Run(a, func(t *testing.T) {
			g := gomega.NewWithT(t)
			p := ianaPolicy()
			p.Resolver = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(a)}, nil
			}
			g.Expect(p.Check(context.Background(), "https://zoned.example.com/v1")).To(gomega.HaveOccurred())
		})
	}
}
