// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

// URLPolicy decides which upstream URLs a provider or a remote MCP server may name. Providers are entered by org admins
// (and by anyone who can write a labelled Secret), and the gateway then sends requests, carrying the
// provider's key, to the URL: without a policy that is a server-side request forgery primitive
// against the node and the cluster. The policy denies, unless the host is in AllowedHosts:
//
//   - loopback, unspecified, link-local, private and shared-address ranges (127/8, ::1, 0/8,
//     169.254/16, fe80::/10, RFC 1918, fc00::/7, 100.64/10), multicast (224.0.0.0/4, ff00::/8),
//     the cloud metadata addresses (169.254.169.254, fd00:ec2::254, 100.100.100.200), the IPv6
//     forms that carry an IPv4 address (::/96, ::ffff:0:0:0/96, 64:ff9b::/96, 64:ff9b:1::/48,
//     2002::/16), and every entry of the IANA IPv4 and IPv6 special-purpose address registries that
//     is not globally reachable (specialPurposes: for example 240.0.0.0/4, 198.18.0.0/15, the
//     documentation ranges, 2001::/23 with Teredo, 5f00::/16; also fec0::/10), whether written as
//     the host or reached by resolving its name. An IPv4-mapped IPv6 address is judged as its IPv4
//     address, and a resolved address without its zone. Private addresses include Kubernetes
//     Services' ClusterIPs;
//   - an IPv6 literal with a zone (fe80::1%eth0), also when AllowedHosts holds the address;
//   - single-label names (they resolve to Services in the gateway's own namespace through the search
//     path) and `localhost`;
//   - names in Koinon's own namespace: <name>.<namespace>.svc[.<cluster domain>] and <name>.<namespace>.
//
// It checks the URL when a provider is saved and again, with a fresh lookup, when the reconciler
// renders it, which narrows DNS rebinding but cannot close it: the gateway resolves the name itself
// at request time. Put a NetworkPolicy on the gateway's egress for a hard limit.
//
// Hosts are read the way a WHATWG URL parser reads them: a host whose last label is a
// number (decimal, 0x hex or leading-0 octal) is an IPv4 address in any of its short forms, so
// 0177.0.0.1, 127.1, 0x7f.0.0.1 and 2130706433 are all 127.0.0.1; one that is not a valid address is
// refused.
//
// AllowedHosts is a platform-level setting (chart value egress.allowedInternalHosts; providers.allowedInternalHosts is a deprecated alias): exact
// hostnames, IPs or CIDRs, each name optionally with a port, such as "ollama.lab.example.com:11434"
// or "10.7.0.0/24". The gateway pod's egress NetworkPolicy is a separate allow list (see the chart).
type URLPolicy struct {
	// Namespace is Koinon's namespace.
	Namespace string
	// AllowedHosts are exempt from every rule above.
	AllowedHosts []string
	// Resolver looks a name up; default net.DefaultResolver.
	Resolver func(ctx context.Context, host string) ([]netip.Addr, error)
	// Search is the resolver of a sandbox guest, for CheckSandbox, CheckSandboxStrict and
	// SandboxDialContext. Nil means SubstrateSearch. A value with no Domains is a guest with no search
	// domains.
	Search *ResolverSearch
}

// ResolverSearch is the resolv.conf of a sandbox guest: what its resolver does to a name that has no
// trailing dot (#1054).
type ResolverSearch struct {
	// Domains is the search list. Empty means the guest has no search domains: it resolves every name as
	// written, and the sandbox refuses a name that does not resolve as written.
	Domains []string
	// Ndots is the "options ndots" value: a name with fewer dots is tried with each search domain first.
	Ndots int
	// ClusterDomain is the cluster's DNS domain (the chart value clusterDomain). A Service name in full is
	// <service>.<namespace>.svc.<ClusterDomain>.
	ClusterDomain string
}

// SubstrateSearch is the resolv.conf measured in a Substrate gVisor actor on kind: the search list and
// ndots come from the worker pod, so the first domain is the worker namespace, not the connector's
// (Substrate internal/ateworker/actornet/etcfiles.go:24-38). The actor's DNS relay answers NXDOMAIN for a
// name that its egress policy does not allow (Substrate internal/atunnel/dns/dnshandler.go:120-122): the
// guest still needs an egress policy that allows the name after expansion. That is the egress layer's
// job, not this check's.
var SubstrateSearch = ResolverSearch{
	Domains:       []string{"ate-workers.svc.cluster.local", "svc.cluster.local", "cluster.local"},
	Ndots:         5,
	ClusterDomain: "cluster.local",
}

// DefaultClusterDomain is the cluster DNS domain when no one sets another (the chart value clusterDomain).
const DefaultClusterDomain = "cluster.local"

// SubstrateSearchFor is SubstrateSearch for a cluster with another DNS domain: the guest copies the search
// list of the worker pod, and that list is built from the cluster domain (ate-workers.svc.<domain>,
// svc.<domain>, <domain>). An empty domain means DefaultClusterDomain.
func SubstrateSearchFor(clusterDomain string) ResolverSearch {
	d := strings.Trim(strings.ToLower(strings.TrimSpace(clusterDomain)), ".")
	if d == "" {
		d = DefaultClusterDomain
	}
	return ResolverSearch{
		Domains:       []string{"ate-workers.svc." + d, "svc." + d, d},
		Ndots:         SubstrateSearch.Ndots,
		ClusterDomain: d,
	}
}

// ValidateClusterDomain refuses a cluster domain that is not a DNS name (no trailing dot, no upper case,
// no empty label), so a typo in the chart value fails at start instead of changing which names the
// connector check accepts. An empty value is valid and means DefaultClusterDomain.
func ValidateClusterDomain(domain string) error {
	if domain == "" {
		return nil
	}
	if len(domain) > 253 {
		return fmt.Errorf("clusterDomain %q is longer than 253 characters", domain)
	}
	for _, label := range strings.Split(domain, ".") {
		ok := label != "" && len(label) <= 63 && label[0] != '-' && label[len(label)-1] != '-'
		for i := 0; ok && i < len(label); i++ {
			c := label[i]
			ok = c == '-' || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		}
		if !ok {
			return fmt.Errorf("clusterDomain %q is not a lower-case DNS name such as cluster.local (no trailing dot, no empty label)", domain)
		}
	}
	return nil
}

func (p URLPolicy) search() ResolverSearch {
	if p.Search == nil {
		return SubstrateSearch
	}
	return *p.Search
}

var (
	metadataAddrs = []netip.Addr{
		netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("100.100.100.200"),
	}
	deniedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fc00::/7"),
		// IPv6 ranges that carry an IPv4 address inside: refused outright rather than unpacked.
		netip.MustParsePrefix("::/96"),           // IPv4-compatible (::127.0.0.1, ::7f00:1)
		netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (SIIT, RFC 2765): a translator, not the IPv4 host, gets it
		netip.MustParsePrefix("64:ff9b::/96"),    // NAT64
		netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
		netip.MustParsePrefix("2002::/16"),       // 6to4
	}
)

// specialPurpose is one entry of the IANA special-purpose address registries (RFC 6890).
type specialPurpose struct {
	prefix netip.Prefix
	name   string
	rfc    string
	// global is the registry's "Globally Reachable" column.
	global bool
}

func sp(prefix, name, rfc string, global bool) specialPurpose {
	return specialPurpose{netip.MustParsePrefix(prefix), name, rfc, global}
}

// specialPurposes is the IANA IPv4 Special-Purpose Address Registry and the IANA IPv6 Special-Purpose
// Address Registry, both as updated 2025-10-09 (https://www.iana.org/assignments/iana-ipv4-special-registry/,
// https://www.iana.org/assignments/iana-ipv6-special-registry/), one row per address block, in registry
// order, with the RFC of each entry. The policy refuses an address when the most specific entry that
// holds it is not globally reachable. The registry marks 192.0.0.0/24 and 2001::/23 False unless a more
// specific entry allows an address, so the entries marked True inside them are allowed: 192.0.0.9/32 and
// 192.0.0.10/32, and 2001:1::1/128 to 2001:1::3/128, 2001:3::/32, 2001:4:112::/48, 2001:20::/28 and
// 2001:30::/28. Where the registry has no True or False, the policy refuses:
//   - 2001::/32 (Teredo) and 2002::/16 (6to4) say "N/A": the address carries an IPv4 address, and an
//     entry with N/A does not allow what its block (2001::/23) refuses;
//   - 192.88.99.0/24 and 2001:10::/28 are terminated (deprecated) and have no value.
//
// The row ::ffff:0:0/96 (IPv4-mapped, False) is not in the table: deniedReason unmaps such an address
// and judges the IPv4 address it carries, which is the address a connection reaches (Go's
// net.Resolver.LookupNetIP can return an IPv4 address in this form). fec0::/10 is not in the
// registry; the last row adds it: site-local, deprecated by RFC 3879, and still routed inside some
// networks.
var specialPurposes = []specialPurpose{
	// IPv4
	sp("0.0.0.0/8", `"This network"`, "RFC 791, Section 3.2", false),
	sp("0.0.0.0/32", `"This host on this network"`, "RFC 1122, Section 3.2.1.3", false),
	sp("10.0.0.0/8", "Private-Use", "RFC 1918", false),
	sp("100.64.0.0/10", "Shared Address Space", "RFC 6598", false),
	sp("127.0.0.0/8", "Loopback", "RFC 1122, Section 3.2.1.3", false),
	sp("169.254.0.0/16", "Link Local", "RFC 3927", false),
	sp("172.16.0.0/12", "Private-Use", "RFC 1918", false),
	sp("192.0.0.0/24", "IETF Protocol Assignments", "RFC 6890, Section 2.1", false),
	sp("192.0.0.0/29", "IPv4 Service Continuity Prefix", "RFC 7335", false),
	sp("192.0.0.8/32", "IPv4 dummy address", "RFC 7600", false),
	sp("192.0.0.9/32", "Port Control Protocol Anycast", "RFC 7723", true),
	sp("192.0.0.10/32", "Traversal Using Relays around NAT Anycast", "RFC 8155", true),
	sp("192.0.0.170/32", "NAT64/DNS64 Discovery", "RFC 8880; RFC 7050, Section 2.2", false),
	sp("192.0.0.171/32", "NAT64/DNS64 Discovery", "RFC 8880; RFC 7050, Section 2.2", false),
	sp("192.0.2.0/24", "Documentation (TEST-NET-1)", "RFC 5737", false),
	sp("192.31.196.0/24", "AS112-v4", "RFC 7535", true),
	sp("192.52.193.0/24", "AMT", "RFC 7450", true),
	sp("192.88.99.0/24", "Deprecated (6to4 Relay Anycast)", "RFC 7526", false), // terminated 2015-03, no value
	sp("192.88.99.2/32", "6a44-relay anycast address", "RFC 6751", false),
	sp("192.168.0.0/16", "Private-Use", "RFC 1918", false),
	sp("192.175.48.0/24", "Direct Delegation AS112 Service", "RFC 7534", true),
	sp("198.18.0.0/15", "Benchmarking", "RFC 2544", false),
	sp("198.51.100.0/24", "Documentation (TEST-NET-2)", "RFC 5737", false),
	sp("203.0.113.0/24", "Documentation (TEST-NET-3)", "RFC 5737", false),
	sp("240.0.0.0/4", "Reserved", "RFC 1112, Section 4", false),
	sp("255.255.255.255/32", "Limited Broadcast", "RFC 8190; RFC 919, Section 7", false),
	// IPv6
	sp("::1/128", "Loopback Address", "RFC 4291", false),
	sp("::/128", "Unspecified Address", "RFC 4291", false),
	sp("64:ff9b::/96", "IPv4-IPv6 Translat.", "RFC 6052", true), // refused by deniedPrefixes all the same
	sp("64:ff9b:1::/48", "IPv4-IPv6 Translat.", "RFC 8215", false),
	sp("100::/64", "Discard-Only Address Block", "RFC 6666", false),
	sp("100:0:0:1::/64", "Dummy IPv6 Prefix", "RFC 9780", false),
	sp("2001::/23", "IETF Protocol Assignments", "RFC 2928", false),
	sp("2001::/32", "TEREDO", "RFC 4380; RFC 8190", false), // N/A in the registry
	sp("2001:1::1/128", "Port Control Protocol Anycast", "RFC 7723", true),
	sp("2001:1::2/128", "Traversal Using Relays around NAT Anycast", "RFC 8155", true),
	sp("2001:1::3/128", "DNS-SD Service Registration Protocol Anycast", "RFC 9665", true),
	sp("2001:2::/48", "Benchmarking", "RFC 5180; RFC Errata 1752", false),
	sp("2001:3::/32", "AMT", "RFC 7450", true),
	sp("2001:4:112::/48", "AS112-v6", "RFC 7535", true),
	sp("2001:10::/28", "Deprecated (previously ORCHID)", "RFC 4843", false), // terminated 2014-03, no value
	sp("2001:20::/28", "ORCHIDv2", "RFC 7343", true),
	sp("2001:30::/28", "Drone Remote ID Protocol Entity Tags (DETs) Prefix", "RFC 9374", true),
	sp("2001:db8::/32", "Documentation", "RFC 3849", false),
	sp("2002::/16", "6to4", "RFC 3056", false), // N/A in the registry
	sp("2620:4f:8000::/48", "Direct Delegation AS112 Service", "RFC 7534", true),
	sp("3fff::/20", "Documentation", "RFC 9637", false),
	sp("5f00::/16", "Segment Routing (SRv6) SIDs", "RFC 9602", false),
	sp("fc00::/7", "Unique-Local", "RFC 4193; RFC 8190", false),
	sp("fe80::/10", "Link-Local Unicast", "RFC 4291", false),
	// Not a registry entry.
	sp("fec0::/10", "Site-Local (deprecated)", "RFC 3879", false),
}

// specialPurposeOf returns the most specific entry of specialPurposes that holds a.
func specialPurposeOf(a netip.Addr) (specialPurpose, bool) {
	var best specialPurpose
	found := false
	for _, e := range specialPurposes {
		if e.prefix.Contains(a) && (!found || e.prefix.Bits() > best.prefix.Bits()) {
			best, found = e, true
		}
	}
	return best, found
}

const localAddress = "a loopback, link-local, private, shared or metadata address"

func deniedAddr(a netip.Addr) bool { return deniedReason(a) != "" }

// InternalAddrClass names the class of a when the policy denies it unless the platform allows it (the
// ranges of DialError.Internal), as the policy's own messages name it, for example "a loopback,
// link-local, private, shared or metadata address". It is "" for an address that the policy allows. The
// class never holds the address.
func InternalAddrClass(a netip.Addr) string { return deniedReason(a) }

// deniedReason returns what a denied address is, and "" for an address the policy allows. The older
// rules come first, so they keep their message; the registry table then refuses the rest.
func deniedReason(a netip.Addr) string {
	// A prefix never contains an address with a zone (netip.Prefix.Contains), so the zone goes first.
	a = a.Unmap().WithZone("")
	if a.IsLoopback() || a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsPrivate() || slices.Contains(metadataAddrs, a) ||
		slices.ContainsFunc(deniedPrefixes, func(p netip.Prefix) bool { return p.Contains(a) }) {
		return localAddress
	}
	if e, ok := specialPurposeOf(a); ok && !e.global {
		return "a special-purpose address that is not globally reachable (" + e.name + ", " + e.rfc + ")"
	}
	return ""
}

// ValidateAllowedHosts refuses an AllowedHosts entry that is a pattern. Entries are matched
// exactly, so a wildcard never matched anything; failing at startup tells the operator instead of
// leaving a setting that looks like it allows a whole domain (ADR 0075, decision 13). A bracketed
// IPv6 literal, with or without a port ("[fd00::1]:11434", as written in a URL), is exact.
func ValidateAllowedHosts(entries []string) error {
	for _, e := range entries {
		e = unbracket(strings.TrimSpace(e))
		if strings.ContainsAny(withoutIPv6Literal(e), "*?[]{}") {
			return fmt.Errorf("egress.allowedInternalHosts entry %q is a pattern; list each host exactly (an IP or a CIDR is fine)", e)
		}
	}
	return nil
}

// withoutIPv6Literal returns e without a leading bracketed IPv6 address, so that the brackets of
// "[fd00::1]" or "[fd00::1]:11434" are not read as a glob class. Anything else is returned as is.
func withoutIPv6Literal(e string) string {
	if !strings.HasPrefix(e, "[") {
		return e
	}
	end := strings.IndexByte(e, ']')
	if end < 0 {
		return e
	}
	if a, err := netip.ParseAddr(e[1:end]); err != nil || !a.Is6() {
		return e
	}
	return e[end+1:]
}

// zoned returns a message for an IPv6 literal with a zone (fe80::1%eth0), and "" for any other host. A
// zone names an interface of this node, so a URL with one names a link-local peer, never a remote
// server. Check and the dialers refuse it before the allow list, as the sandbox host rule does.
func zoned(host string) string {
	if a, err := netip.ParseAddr(host); err == nil && a.Zone() != "" {
		return "an IPv6 zone is not allowed; write the address without %zone"
	}
	return ""
}

// allowedAddr reports whether an AllowedHosts entry (an IP or a CIDR) covers a.
func (p URLPolicy) allowedAddr(a netip.Addr) bool {
	a = a.Unmap()
	for _, e := range p.AllowedHosts {
		e = unbracket(strings.TrimSpace(e))
		if pre, err := netip.ParsePrefix(e); err == nil && pre.Contains(a) {
			return true
		}
		if ip, err := netip.ParseAddr(e); err == nil && ip.Unmap() == a {
			return true
		}
	}
	return false
}

// unbracket turns an entry such as "[fd00::1]" into "fd00::1", as the entry is written in a url.
// An entry with a port ("[fd00::1]:443") stays as it is.
func unbracket(e string) string {
	if strings.HasPrefix(e, "[") && strings.HasSuffix(e, "]") {
		return e[1 : len(e)-1]
	}
	return e
}

func (p URLPolicy) allowedName(host, hostport string) bool {
	for _, a := range p.AllowedHosts {
		a = unbracket(strings.ToLower(strings.TrimSpace(a)))
		if a != "" && (a == host || a == hostport) {
			return true
		}
	}
	return false
}

// resolves says host resolves as given, so a search domain may be the reason.
func (p URLPolicy) resolves(ctx context.Context, host string) bool {
	_, err := p.lookup(ctx, host)
	return err == nil
}

func (p URLPolicy) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if p.Resolver != nil {
		return p.Resolver(ctx, host)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// whatwgIPv4 reads host as the WHATWG URL standard's IPv4 parser does. numeric is true when the
// host's last label is a number, which makes it an IPv4 address or invalid; ok is false for an
// invalid one.
func whatwgIPv4(host string) (addr netip.Addr, numeric, ok bool) {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" && len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	isNum := func(s string) bool {
		if s == "" {
			return false
		}
		digits, valid := s, "0123456789"
		if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
			digits, valid = s[2:], "0123456789abcdefABCDEF"
		}
		return strings.Trim(digits, valid) == ""
	}
	if !isNum(parts[len(parts)-1]) {
		return netip.Addr{}, false, false
	}
	if len(parts) > 4 {
		return netip.Addr{}, true, false
	}
	nums := make([]uint64, len(parts))
	for i, s := range parts {
		var v uint64
		var err error
		switch {
		case s == "":
			return netip.Addr{}, true, false
		case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
			if len(s) == 2 {
				v = 0
			} else if v, err = strconv.ParseUint(s[2:], 16, 64); err != nil {
				return netip.Addr{}, true, false
			}
		case len(s) > 1 && s[0] == '0':
			if v, err = strconv.ParseUint(s[1:], 8, 64); err != nil {
				return netip.Addr{}, true, false
			}
		default:
			if v, err = strconv.ParseUint(s, 10, 64); err != nil {
				return netip.Addr{}, true, false
			}
		}
		nums[i] = v
	}
	for _, v := range nums[:len(nums)-1] {
		if v > 255 {
			return netip.Addr{}, true, false
		}
	}
	last := nums[len(nums)-1]
	if last >= 1<<(8*(5-uint(len(nums)))) {
		return netip.Addr{}, true, false
	}
	ip := last
	for i, v := range nums[:len(nums)-1] {
		ip += v << (8 * (3 - uint(i)))
	}
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(ip)) //nolint:gosec // ip < 2^32 was checked above
	return netip.AddrFrom4(b), true, true
}

// endpoint reads a URL's host and port once, for every allow-list decision (#1054). host is lower case
// without a trailing dot. hostport is "host:port" with the default port of the scheme made explicit
// (http 80, https 443), so "host:443" matches both https://host and https://host:443. An allow-list entry
// without a port matches every port of the host (the documented meaning of egress.allowedInternalHosts);
// an entry with a port matches that port only. The port never changes the host decision: the host rules
// read Hostname() only.
func endpoint(u *url.URL) (host, hostport string) {
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if n, err := strconv.Atoi(port); err == nil {
		port = strconv.Itoa(n) // 0443 is port 443
	}
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if port == "" {
		return host, host
	}
	return host, net.JoinHostPort(host, port)
}

// checkPort refuses a port that no connection can use.
func checkPort(u *url.URL) error {
	port := u.Port()
	if port == "" {
		return nil
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return invalid("the url's port %q is not a port number from 1 to 65535", port)
	}
	return nil
}

// DialFailure is the class of a failed dial of the policy's dialers. The set is fixed, so a caller can map
// it to a fixed reason (the gateway's egress refusal, issue #1785).
type DialFailure string

// The classes of a DialError.
const (
	// DialPolicy: the policy refused the host by name, or refused every address it resolves to.
	DialPolicy DialFailure = "policy"
	// DialLookup: the DNS lookup answered that the name does not exist (NXDOMAIN, or no record of the
	// type), or gave no address.
	DialLookup DialFailure = "lookup"
	// DialLookupTemporary: the DNS lookup gave no answer about the name: a timeout, SERVFAIL, another server
	// failure (REFUSED, NOTIMP, FORMERR) or any other lookup error. Only a timeout or a temporary failure is
	// also a *TemporaryError (IsTemporary): the other failures keep the error they had before.
	DialLookupTemporary DialFailure = "lookup_temporary"
	// DialCanceled: the caller canceled the dial during the lookup. It says nothing about the name.
	DialCanceled DialFailure = "canceled"
	// DialConnect: the connection to an address that the policy allowed failed.
	DialConnect DialFailure = "connect"
)

// DialError is a failed dial of the policy's dialers. It wraps the error that the dialer returned before
// this type existed (an *InvalidError, a *TemporaryError or the error of net.Dialer), so errors.As and
// IsTemporary find it, and its text does not change.
type DialError struct {
	Failure DialFailure
	// Addr is the address that the dialer refused or could not connect to. It is the zero Addr when the
	// failure comes before an address (a refusal by name, a lookup).
	Addr netip.Addr
	// Internal says that Addr is in a range the policy denies unless the platform allows it: a private,
	// loopback, link-local or other special-purpose address. A connect failure to such an address can come
	// from a NetworkPolicy of the caller's pod, not from the host.
	Internal bool
	Err      error
}

func (e *DialError) Error() string { return e.Err.Error() }
func (e *DialError) Unwrap() error { return e.Err }

// Timeout passes on the Timeout of the net.Error in the chain. net/http wraps a dial error in a
// *url.Error, whose Timeout asks its direct cause only, so without this method a dial timeout through a
// policy dialer would not be a timeout for the client.
func (e *DialError) Timeout() bool {
	var ne net.Error
	return errors.As(e.Err, &ne) && ne.Timeout()
}

// Temporary passes on the Temporary of the net.Error in the chain, as Timeout does.
func (e *DialError) Temporary() bool {
	var ne interface{ Temporary() bool }
	return errors.As(e.Err, &ne) && ne.Temporary()
}

// DialContext is a net.Dialer DialContext that connects only to addresses the policy allows. It is
// for clients that call a URL Check accepted: it closes the window between the check and the
// connection (DNS rebinding) by checking the addresses it dials. A host the platform allowed by
// name is dialled as given.
func (p URLPolicy) DialContext(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialer(d, false)
}

// dialer is DialContext. With absolute it looks a name up as the sandbox does, as an absolute name with
// no search domains, and dials the addresses of that one lookup, so the check and the connection agree.
func (p URLPolicy) dialer(d *net.Dialer, absolute bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		given := strings.ToLower(host)
		if absolute {
			if err := p.sandboxHost(given, "the host"); err != nil {
				return nil, &DialError{Failure: DialPolicy, Err: err}
			}
		}
		host = strings.TrimSuffix(given, ".")
		if why := zoned(host); why != "" {
			return nil, &DialError{Failure: DialPolicy, Err: invalid("the host %q is refused: %s", host, why)}
		}
		allowed := p.allowedName(host, net.JoinHostPort(host, port))
		if allowed && !absolute {
			// The net.Dialer resolves the name, so the address is not known here.
			return d.DialContext(ctx, network, addr)
		}
		var addrs []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			addrs = []netip.Addr{ip}
		} else {
			name := host
			if absolute {
				name += "."
			}
			if addrs, err = p.lookup(ctx, name); err != nil {
				return nil, p.lookupError(host, absolute, err)
			}
		}
		var last error
		for _, a := range addrs {
			if !allowed && deniedAddr(a) && !p.allowedAddr(a) {
				last = &DialError{Failure: DialPolicy, Addr: a, Internal: true, Err: invalid("the host %q resolves to an address the egress policy denies", host)}
				continue
			}
			c, err := d.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
			if err == nil {
				return c, nil
			}
			last = &DialError{Failure: DialConnect, Addr: a, Internal: deniedAddr(a), Err: err}
		}
		if last == nil {
			last = &DialError{Failure: DialLookup, Err: errors.New("no address")}
		}
		return nil, last
	}
}

// lookupError is the error of the dialer when the lookup of host failed with err. Only a definite answer
// that the name does not exist is DialLookup; a cancel is DialCanceled, and every other failure says nothing
// about the name (DialLookupTemporary). The lookup error stays in the chain in each case, a context error
// included.
func (p URLPolicy) lookupError(host string, absolute bool, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return &DialError{Failure: DialCanceled, Err: fmt.Errorf("the DNS lookup of the host %q was canceled: %w", host, err)}
	case isNoSuchHost(err):
		if absolute {
			err = p.unresolved(host, err)
		}
		return &DialError{Failure: DialLookup, Err: err}
	}
	if absolute {
		if isTemporaryLookup(err) {
			err = &TemporaryError{Msg: fmt.Sprintf("the host %q could not be checked, the DNS lookup of the absolute name failed: %v", host, err), Err: err}
		} else {
			err = p.unresolved(host, err)
		}
	}
	return &DialError{Failure: DialLookupTemporary, Err: err}
}

// unresolved is the refusal of a host whose absolute name did not resolve. It wraps the lookup error.
func (p URLPolicy) unresolved(host string, err error) error {
	return &InvalidError{
		Msg: fmt.Sprintf("the host %q does not resolve as an absolute name, and a name without a trailing dot may be expanded by a search domain: %s", host, p.fullNameHint(host)),
		Err: err,
	}
}

// Check returns an *InvalidError when rawURL names a host the policy denies. A name that does not
// resolve passes: nothing is reachable through it now, and the check runs again at render.
func (p URLPolicy) Check(ctx context.Context, rawURL string) error {
	return p.check(ctx, rawURL, lookupSoft)
}

// CheckStrict is Check for rendering: a name that cannot be resolved is refused too, so a failing
// resolver cannot be used to get past the policy. A URL with '$' is refused as well: the gateway's
// config loader would read $NAME in it as an environment variable, and gateway.State.Validate
// refuses the whole state for it, so a row saved before the validators refused '$' is reported and
// left out here instead of stopping every org's config (#668).
func (p URLPolicy) CheckStrict(ctx context.Context, rawURL string) error {
	if strings.Contains(rawURL, "$") {
		return invalid("url must not contain '$': the gateway's config loader reads $NAME as an environment variable")
	}
	return p.check(ctx, rawURL, lookupStrict)
}

// ReasonHostNotFound is the InvalidError reason of a write that names a public host that does not exist.
const ReasonHostNotFound = "HOST_NOT_FOUND"

// CheckResolvable is Check for a write: a public name (one under an ICANN top-level domain, see publicName) that DNS
// answers with NXDOMAIN is refused, so a typo shows when a server is saved and not as a silent "not served" later
// (#1594). Every other lookup failure passes, as for Check, and the reconciler reports it as "Not served" at render: a
// timeout or SERVFAIL says nothing about the name, and the API cannot judge a name it may not see from where it runs
// (a cluster Service, a name that only the sandbox network or a private zone serves, or any name on a machine with no
// DNS). It also refuses '$', as CheckStrict does.
func (p URLPolicy) CheckResolvable(ctx context.Context, rawURL string) error {
	if strings.Contains(rawURL, "$") {
		return invalid("url must not contain '$': the gateway's config loader reads $NAME as an environment variable")
	}
	return p.check(ctx, rawURL, lookupWrite)
}

// lookupMode is what check does when the host's DNS lookup fails.
type lookupMode int

const (
	// lookupSoft passes the host: nothing is reachable through it now (Check).
	lookupSoft lookupMode = iota
	// lookupStrict refuses the host, or returns a TemporaryError for a timeout or SERVFAIL (CheckStrict).
	lookupStrict
	// lookupWrite refuses only NXDOMAIN of a public name and passes every other failure (CheckResolvable).
	lookupWrite
)

// nonPublicSuffixes are special-use names under an ICANN top-level domain that a private resolver answers (RFC 8375).
var nonPublicSuffixes = []string{"home.arpa"}

// publicName reports whether host (lower case, no trailing dot) is a name that public DNS answers for, so that an
// NXDOMAIN from the API's resolver is a verdict on the name. A name under the cluster domain or a Service suffix, under
// a top-level domain that is not ICANN's (.internal, .local, .lan, .corp, .test) or under a special-use suffix is
// served, if at all, by a resolver that the API may not use.
func (p URLPolicy) publicName(host string) bool {
	for _, d := range []string{p.search().ClusterDomain, DefaultClusterDomain} {
		d = strings.Trim(strings.ToLower(d), ".")
		if d != "" && (host == d || strings.HasSuffix(host, "."+d)) {
			return false
		}
	}
	if strings.HasSuffix(host, ".svc") || strings.Contains(host, ".svc.") {
		return false
	}
	for _, s := range nonPublicSuffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return false
		}
	}
	_, icann := publicsuffix.PublicSuffix(host)
	return icann
}

// CheckSandbox is Check for a URL that also becomes sandbox egress, such as a connector's base URL (#1054).
// The guest resolves a name with the search list and ndots of URLPolicy.Search (default SubstrateSearch,
// measured in a Substrate guest on kind), while the API pod resolves it with its own search domains. A name
// that a search domain can turn into another name works in one place and fails or reaches a different
// Service in the other. CheckSandbox refuses such a name (ShortName) before any allow-list entry is read.
// It also looks the host up as an absolute name, as the guest does, and applies the address rules to those
// addresses; a name that only the relative lookup resolves is refused. Like Check, it passes a name that
// does not resolve at all. The guest still needs an egress policy that allows the name; that is the egress
// layer's job, not this check's.
func (p URLPolicy) CheckSandbox(ctx context.Context, rawURL string) error {
	return p.checkSandbox(ctx, rawURL, false)
}

// CheckSandboxStrict is CheckStrict with the rule of CheckSandbox, for rendering: a timeout or a temporary
// DNS failure of the absolute lookup returns a TemporaryError (the caller retries); any other failure of the
// absolute lookup refuses the URL.
func (p URLPolicy) CheckSandboxStrict(ctx context.Context, rawURL string) error {
	return p.checkSandbox(ctx, rawURL, true)
}

func (p URLPolicy) checkSandbox(ctx context.Context, rawURL string, strict bool) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return invalid("url must be an http(s) URL")
	}
	if err := p.sandboxHost(strings.ToLower(u.Hostname()), "the url's host"); err != nil {
		return err
	}
	check := p.Check
	if strict {
		check = p.CheckStrict
	}
	if err := check(ctx, rawURL); err != nil {
		return err
	}
	host, hostport := endpoint(u)
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	addrs, err := p.lookup(ctx, host+".")
	if err != nil {
		if isTemporaryLookup(err) {
			// The lookup did not answer: it says nothing about the name. A short name is refused only on
			// a definite "not found" of the absolute name, never on a timeout, so the caller retries.
			if strict || p.resolves(ctx, host) {
				return &TemporaryError{Msg: fmt.Sprintf("the url's host %q could not be checked, the DNS lookup of the absolute name failed: %v", host, err), Err: err}
			}
			return nil
		}
		if _, relErr := p.lookup(ctx, host); relErr == nil {
			return invalid("the url's host %q is a short name: %s", host, p.fullNameHint(host))
		}
		if strict {
			return invalid("the url's host %q does not resolve as an absolute name, and a name without a trailing dot may be expanded by a search domain: %s", host, p.fullNameHint(host))
		}
		return nil
	}
	if p.allowedName(host, hostport) {
		return nil
	}
	for _, a := range addrs {
		if why := deniedReason(a); why != "" && !p.allowedAddr(a) {
			return invalid("the url's host %q is not allowed: it resolves to %s (a platform admin can allow it with egress.allowedInternalHosts)", host, why)
		}
	}
	return nil
}

// SandboxDialContext is DialContext for clients of connector URLs. It refuses a short name, and it
// resolves the host once, as an absolute name, as the sandbox does. It dials only the addresses of that
// lookup, so a name that the API pod would expand through a search domain is never dialled.
func (p URLPolicy) SandboxDialContext(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialer(d, true)
}

// GatewayDialContext is the dialer of the gateway's egress routes (#1086). It resolves every name once, as
// an absolute name, so the gateway pod's search domains never turn a route host into a Service name, and
// it dials only the addresses of that lookup. Before it resolves, it refuses by name what check refuses by
// name: a single label, localhost, a numeric host that resolvers read in different ways, and a name in
// Koinon's own namespace. The address rules then apply as in DialContext, so an allowed CIDR that holds
// a ClusterIP still does not open Koinon's own Services by name. The name rules apply to an allowed name
// too. An allowed CIDR admits every route host that resolves into it, a public name included: the
// platform allows a range for every route.
func (p URLPolicy) GatewayDialContext(d *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	q := p
	// The gateway asks for absolute names, so no search list applies; ShortName then refuses a single
	// label and the .svc forms only.
	q.Search = &ResolverSearch{ClusterDomain: p.search().ClusterDomain}
	dial := q.dialer(d, true)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if why := p.ownName(host); why != "" {
			return nil, &DialError{Failure: DialPolicy, Err: invalid("the host %q is refused: %s", host, why)}
		}
		return dial(ctx, network, addr)
	}
}

// ownName returns why a host names the gateway or Koinon's own namespace, and "" for any other host. A
// Service name in the namespace is refused in every form and for every cluster DNS domain
// (<svc>.<ns>.svc, <svc>.<ns>.svc.<any domain>). The short form <svc>.<ns> is refused too, unless the
// namespace is a public suffix (a namespace "dev" must not refuse registry.example.dev); the absolute
// lookup of the dialer keeps that form from reaching a Service in any case.
func (p URLPolicy) ownName(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	switch {
	case host == "localhost" || strings.HasSuffix(host, ".localhost"):
		return "it is the gateway itself"
	case p.Namespace == "":
		return ""
	}
	ns := strings.ToLower(p.Namespace)
	if strings.HasSuffix(host, "."+ns+".svc") || strings.Contains(host, "."+ns+".svc.") {
		return "it is in Koinon's own namespace"
	}
	if _, icann := publicsuffix.PublicSuffix(ns); !icann && strings.HasSuffix(host, "."+ns) {
		return "it is in Koinon's own namespace"
	}
	return ""
}

// sandboxHost is the host rule of the sandbox URL check and dial: a numeric host that a resolver could read
// differently (numericHost), then a name that a search domain would expand (ShortName). host is lower case
// and as written, with its trailing dot if it has one.
func (p URLPolicy) sandboxHost(host, subject string) error {
	if why := numericHost(host); why != "" {
		return invalid("%s %q is not a plain IP address or a name: %s", subject, host, why)
	}
	if why := p.ShortName(host); why != "" {
		return invalid("%s %q is a short name: %s", subject, host, why)
	}
	return nil
}

// numericHost returns a message for a host that is written with numbers but is not an address in the one form
// that every resolver reads the same way, and "" for any other host. Resolvers disagree about numbers:
// inet_aton and the WHATWG URL parser read 0x7f.1, 2130706433 and 0177.0.0.1 as 127.0.0.1, a DNS-only resolver
// looks them up as names, and a trailing dot makes 10.0.0.1. a name for some and an address for others. A
// check that read one way and a guest that read the other would apply the address rules to the wrong
// host. So the rule is closed, not a list of forms: a host is allowed to be a number only when it is an
// IPv4 address as four decimal numbers without leading zeros (10.0.0.1), or an IPv6 address
// ([::1], [fd00::1]) without a zone, and in neither case with a trailing dot. Every other host whose last
// label is a number (decimal, 0x hex or leading-0 octal, one to four labels, with or without a trailing
// dot) is refused. A name whose last label is not a number (1.2.3.4.example.com) is a name.
func numericHost(host string) string {
	bare := strings.TrimSuffix(host, ".")
	if a, err := netip.ParseAddr(bare); err == nil {
		switch {
		case bare != host:
			return "an address with a trailing dot is a name to some resolvers; write the address without the dot"
		case a.Zone() != "":
			return "an IPv6 zone is not allowed; write the address without %zone"
		}
		return ""
	}
	if _, numeric, _ := whatwgIPv4(bare); numeric {
		return "resolvers read a numeric host in different ways (0x7f.1, 2130706433 and 0177.0.0.1 are all 127.0.0.1 for some of them); write an IPv4 address as four decimal numbers (10.0.0.1), or use a DNS name"
	}
	return ""
}

func (p URLPolicy) fullNameHint(host string) string {
	domain := strings.Trim(strings.ToLower(p.search().ClusterDomain), ".")
	if domain == "" {
		domain = DefaultClusterDomain
	}
	var full string
	switch {
	case strings.HasSuffix(host, ".svc"):
		full = "such as " + host + "." + domain
	case strings.HasSuffix(host, ".svc.cluster") && strings.HasPrefix(domain, "cluster."):
		full = "such as " + host + strings.TrimPrefix(domain, "cluster")
	case !strings.Contains(host, "."):
		full = "such as " + host + ".<namespace>.svc." + domain
	case strings.Count(host, ".") == 1:
		full = "such as " + host + ".svc." + domain
	default:
		full = "the fully qualified name of the host (for a cluster Service, <service>.<namespace>.svc." + domain + ")"
	}
	return "write the full name, " + full
}

// ShortName returns, for a host that the guest's resolver would expand into a name other than the one
// written, a message that names the full form to write; it returns "" for any other host. A single label
// ("intranet") is refused in every case. With no search domains the rest of the rule is static too: a Service
// name that ends in ".svc" or ".svc.cluster" ("gitea.ns.svc") is a search-path name in every cluster;
// CheckSandbox adds the names that only a lookup shows ("gitea.ns"). With a search list (the Substrate
// guest), the resolver tries a name with fewer dots than Ndots with each search domain first, so every such
// name is refused unless it is the full Service form (<service>.<namespace>.svc.<ClusterDomain>) or a
// public FQDN (its last label is in the public suffix list). A name with one trailing dot is absolute and
// accepted, except a single label. IP literals in any WHATWG form are not names. Case does not matter; more
// than one trailing dot is an empty label and is refused.
func (p URLPolicy) ShortName(host string) string {
	host = strings.ToLower(host)
	absolute := strings.HasSuffix(host, ".")
	host = strings.TrimSuffix(host, ".")
	switch {
	case host == "":
		return ""
	case strings.HasSuffix(host, "."):
		return "the name has an empty label; write the full name without extra dots"
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	if _, numeric, _ := whatwgIPv4(host); numeric {
		return ""
	}
	if !strings.Contains(host, ".") {
		return p.fullNameHint(host)
	}
	rs := p.search()
	if len(rs.Domains) == 0 {
		if strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster") {
			return p.fullNameHint(host)
		}
		return ""
	}
	if absolute {
		return ""
	}
	domain := strings.Trim(strings.ToLower(rs.ClusterDomain), ".")
	if domain != "" && strings.HasSuffix(host, ".svc."+domain) && strings.Count(strings.TrimSuffix(host, ".svc."+domain), ".") >= 1 {
		return ""
	}
	if strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster") {
		return p.fullNameHint(host)
	}
	suffix, icann := publicsuffix.PublicSuffix(host)
	public := icann || strings.Contains(suffix, ".")
	// <service>.<namespace>: the resolver falls back to the search list after the absolute name fails,
	// at any ndots, so a search domain can turn it into a Service name.
	if !public && strings.Count(host, ".") == 1 && domain != "" {
		for _, d := range rs.Domains {
			d = strings.Trim(strings.ToLower(d), ".")
			if d == "svc."+domain || strings.HasSuffix(d, ".svc."+domain) {
				return p.fullNameHint(host)
			}
		}
	}
	if strings.Count(host, ".") >= rs.Ndots || public {
		return ""
	}
	return p.fullNameHint(host)
}

func (p URLPolicy) check(ctx context.Context, rawURL string, mode lookupMode) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return invalid("url must be an http(s) URL")
	}
	if err := checkPort(u); err != nil {
		return err
	}
	host := strings.ToLower(u.Hostname())
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return invalid("the url's host must be ASCII; write an internationalised name in its xn-- form")
		}
	}
	if strings.ContainsAny(host, "*?[]{}") {
		// Never an exact host, and never allow-listable: a pattern is how the DNS exfiltration
		// channel of a wildcard egress rule opens (ADR 0075, decision 13).
		return invalid("the url's host %q is a pattern; name the host exactly, because wildcard hosts reopen a DNS exfiltration channel", host)
	}
	if why := zoned(host); why != "" {
		return invalid("the url's host %q is not allowed: %s", host, why)
	}
	if name, hostport := endpoint(u); p.allowedName(name, hostport) {
		return nil
	}
	deny := func(why string) error {
		return invalid("the url's host %q is not allowed: %s (a platform admin can allow it with egress.allowedInternalHosts)", host, why)
	}
	check := func(a netip.Addr, how string) error {
		if why := deniedReason(a); why != "" && !p.allowedAddr(a) {
			return deny(how + " " + why)
		}
		return nil
	}
	if ip, err := netip.ParseAddr(host); err == nil { // an IPv6 literal (brackets already stripped)
		return check(ip, "it is")
	}
	if ip, numeric, ok := whatwgIPv4(host); numeric {
		if !ok {
			return deny("it is not a valid IP address, and a URL parser would not read it as a name")
		}
		return check(ip, "it is")
	}
	host = strings.TrimSuffix(host, ".")
	switch {
	case host == "localhost" || strings.HasSuffix(host, ".localhost"):
		return deny("it is the gateway itself")
	case !strings.Contains(host, "."):
		return deny("a name without a dot resolves to a Service in Koinon's namespace")
	}
	if ns := p.Namespace; ns != "" {
		for _, suffix := range []string{"." + ns + ".svc", "." + ns + ".svc." + p.search().ClusterDomain, "." + ns + ".svc." + DefaultClusterDomain, "." + ns} {
			if strings.HasSuffix(host, suffix) {
				return deny("it is in Koinon's own namespace")
			}
		}
	}
	addrs, err := p.lookup(ctx, host)
	if err != nil {
		switch mode {
		case lookupWrite:
			if isNoSuchHost(err) && p.publicName(host) {
				return &InvalidError{
					Msg:    fmt.Sprintf("the url's host %q does not exist: the DNS lookup found no such name. Check the spelling of the host", host),
					Reason: ReasonHostNotFound,
				}
			}
		case lookupStrict:
			if isTemporaryLookup(err) {
				// A timeout or SERVFAIL is not a verdict on the host: the caller retries. The policy still
				// fails closed, because the error is not nil and nothing is allowed meanwhile.
				return &TemporaryError{Msg: fmt.Sprintf("the url's host %q could not be checked, its DNS lookup failed: %v", host, err), Err: err}
			}
			if isNoSuchHost(err) {
				// A definite answer, not a policy verdict: the name does not exist. No hint about
				// egress.allowedInternalHosts, which cannot help (#1594).
				return invalid("the url's host %q does not exist: the DNS lookup found no such name. Check the spelling of the host", host)
			}
			return deny("it cannot be resolved, and the policy fails closed")
		}
		return nil
	}
	for _, a := range addrs {
		if err := check(a, "it resolves to"); err != nil {
			return err
		}
	}
	return nil
}
