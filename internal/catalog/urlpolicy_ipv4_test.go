// SPDX-License-Identifier: Apache-2.0

package catalog_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
)

// The IPv4 ranges the URL policy refuses are those in the URLPolicy doc comment: loopback 127/8,
// 0/8, link-local 169.254/16, RFC 1918 (10/8, 172.16/12, 192.168/16), shared address space
// 100.64/10, multicast, and the cloud metadata addresses. The host is read as the WHATWG URL
// standard reads it (#1054): a numeric last label is an IPv4 address in any short form, and a number
// too large for its form is no address at all. Every expected value below is a literal.
// The IPv4 ranges the URL policy refuses are those in the URLPolicy doc comment: loopback 127/8,
// 0/8, link-local 169.254/16, RFC 1918 (10/8, 172.16/12, 192.168/16), shared address space
// 100.64/10, multicast, and the cloud metadata addresses. The host is read as the WHATWG URL
// standard reads it (#1054): a numeric last label is an IPv4 address in any short form, and a number
// too large for its form is no address at all. Every expected value below is a literal.
func ipv4Policy() catalog.URLPolicy {
	return catalog.URLPolicy{
		Namespace: "koinon",
		Resolver: func(context.Context, string) ([]netip.Addr, error) {
			return nil, errors.New("no such host")
		},
	}
}

type hostCase struct{ name, host string }

// checkHosts runs Check on each host. An empty want means the host is allowed; else it must be
// refused with an error that holds want.
func checkHosts(t *testing.T, cases []hostCase, want string) {
	t.Helper()
	p := ipv4Policy()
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

// TestURLPolicyDeniedRangeEdges refuses the first and last address of each denied range as a denied address.
func TestURLPolicyDeniedRangeEdges(t *testing.T) {
	cases := []hostCase{
		{"0/8 first", "0.0.0.0"},
		{"0/8 last", "0.255.255.255"},
		{"10/8 first", "10.0.0.0"},
		{"10/8 last", "10.255.255.255"},
		{"100.64/10 first", "100.64.0.0"},
		{"100.64/10 last", "100.127.255.255"},
		{"127/8 first", "127.0.0.0"},
		{"127/8 last", "127.255.255.255"},
		{"169.254/16 first", "169.254.0.0"},
		{"169.254/16 last", "169.254.255.255"},
		{"metadata, AWS and others", "169.254.169.254"},
		{"metadata, Alibaba", "100.100.100.200"},
		{"172.16/12 first", "172.16.0.0"},
		{"172.16/12 last", "172.31.255.255"},
		{"192.168/16 first", "192.168.0.0"},
		{"192.168/16 last", "192.168.255.255"},
		{"multicast first", "224.0.0.0"},
		{"multicast last", "239.255.255.255"},
		{"IPv4-mapped IPv6 of 10/8 first", "[::ffff:10.0.0.0]"},
		{"IPv4-mapped IPv6 of 100.64/10 last", "[::ffff:100.127.255.255]"},
		{"IPv4-mapped IPv6 of loopback", "[::ffff:127.0.0.1]"},
		{"IPv4-mapped IPv6 of metadata", "[::ffff:169.254.169.254]"},
		{"IPv4-mapped IPv6 of 172.16/12 last", "[::ffff:172.31.255.255]"},
		{"IPv4-mapped IPv6 of 192.168/16 first", "[::ffff:192.168.0.0]"},
	}
	checkHosts(t, cases, "a loopback, link-local, private, shared or metadata address")
}

// TestURLPolicyAllowedJustOutsideRanges allows the address just outside each denied range.
func TestURLPolicyAllowedJustOutsideRanges(t *testing.T) {
	cases := []hostCase{
		{"below 10/8", "9.255.255.255"},
		{"above 10/8", "11.0.0.0"},
		{"above 0/8", "1.0.0.0"},
		{"below 100.64/10", "100.63.255.255"},
		{"above 100.64/10", "100.128.0.0"},
		{"below 127/8", "126.255.255.255"},
		{"above 127/8", "128.0.0.0"},
		{"below 169.254/16", "169.253.255.255"},
		{"above 169.254/16", "169.255.0.0"},
		{"below 172.16/12", "172.15.255.255"},
		{"above 172.16/12", "172.32.0.0"},
		{"below 192.168/16", "192.167.255.255"},
		{"above 192.168/16", "192.169.0.0"},
		{"below multicast", "223.255.255.255"},
		{"IPv4-mapped IPv6 of a public address", "[::ffff:8.8.8.8]"},
		{"IPv4-mapped IPv6 just below 10/8", "[::ffff:9.255.255.255]"},
		{"IPv4-mapped IPv6 just above 192.168/16", "[::ffff:192.169.0.0]"},
	}
	checkHosts(t, cases, "")
}

// TestURLPolicyShortFormUpToLimit reads the last number of a short IPv4 form up to its limit.
func TestURLPolicyShortFormUpToLimit(t *testing.T) {
	cases := []hostCase{
		{"one number, below the limit 2^24 * 8", "134217727"},
		{"two numbers, 8.16777215 is 8.255.255.255", "8.16777215"},
		{"three numbers, 8.8.65535 is 8.8.255.255", "8.8.65535"},
		{"four numbers, 8.8.8.255", "8.8.8.255"},
		{"four numbers, octal first, 010.8.8.8 is 8.8.8.8", "010.8.8.8"},
		{"four numbers, hex, 0x8.0x8.0x8.0x8 is 8.8.8.8", "0x8.0x8.0x8.0x8"},
		{"hex, two numbers, 8.0xffffff", "8.0xffffff"},
		{"octal, two numbers, 8.077777777", "8.077777777"},
		{"hex, one number, 0x7ffffff", "0x7ffffff"},
		{"one number, 223.255.255.255", "3758096383"},
	}
	checkHosts(t, cases, "")
}

// TestURLPolicyShortFormOverLimit refuses a last number one above its limit as no valid address.
func TestURLPolicyShortFormOverLimit(t *testing.T) {
	cases := []hostCase{
		{"one number, 2^32", "4294967296"},
		{"one number, hex 2^32", "0x100000000"},
		{"one number, octal 2^32", "040000000000"},
		{"two numbers, 8.2^24", "8.16777216"},
		{"two numbers, hex 8.0x1000000", "8.0x1000000"},
		{"three numbers, 8.8.2^16", "8.8.65536"},
		{"four numbers, 8.8.8.256", "8.8.8.256"},
		{"five numbers", "8.8.8.8.8"},
	}
	checkHosts(t, cases, "not a valid IP address")
}

// TestURLPolicyShortFormLargestDenied reads the largest number of each form as the address it names.
func TestURLPolicyShortFormLargestDenied(t *testing.T) {
	cases := []hostCase{
		{"two numbers, 127.16777215 is 127.255.255.255", "127.16777215"},
		{"three numbers, 10.255.65535 is 10.255.255.255", "10.255.65535"},
		{"four numbers, 10.255.255.255", "10.255.255.255"},
		{"four numbers, octal, 0177.0.0.1 is 127.0.0.1", "0177.0.0.1"},
		{"four numbers, hex, 0x7f.0.0.1 is 127.0.0.1", "0x7f.0.0.1"},
		{"four numbers, 0x64.0x40.0.0x1 is 100.64.0.1", "0x64.0x40.0.0x1"},
		{"four numbers, 0xa9.0xfe.0xa9.0xfe is metadata", "0xa9.0xfe.0xa9.0xfe"},
		{"three numbers, 0x64.0x40.1 is 100.64.0.1", "0x64.0x40.1"},
		{"one number, 2^24 * 10 + 2^24 - 1 is 10.255.255.255", "184549375"},
		{"hex, two numbers, 127.0xffffff", "127.0xffffff"},
	}
	checkHosts(t, cases, "a loopback, link-local, private, shared or metadata address")
}
