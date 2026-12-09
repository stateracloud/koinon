// SPDX-License-Identifier: Apache-2.0

package leakguard

import (
	"context"
	"encoding/base32"
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf16"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// doc.go says chunks of 16 or more decoded bytes decode. Base32 of 16 to 19 bytes has a short last
// block (2, 4, 5 or 7 symbols): it decodes like base64 of the same bytes. The encoded inputs come
// from the standard library's encoders.
var _ = Describe("base32 with a short last block", func() {
	DescribeTable("decodes like base64",
		func(n int) {
			Expect(decodeBase64(std64(plain[:n]))).To(ContainElement(HavePrefix(plain[:n])))
			Expect(decodeBase32(std32(plain[:n]))).To(ContainElement(HavePrefix(plain[:n])))
		},
		Entry("16 bytes", 16), Entry("17 bytes", 17), Entry("18 bytes", 18), Entry("19 bytes", 19),
	)

	// inputs a round-trip fuzz found: 16 bytes (a short last block alone), and 24 bytes (whose last
	// byte was decoded from the wrong symbols)
	DescribeTable("decodes the whole value, last byte included",
		func(text string) {
			Expect(decodeBase32(base32.StdEncoding.EncodeToString([]byte(text)))).To(ContainElement(HavePrefix(text)))
			Expect(decodeBase32(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(text)))).
				To(ContainElement(HavePrefix(text)))
		},
		Entry("16 digits", "0000000000000000"),
		Entry("24 digits", "000101000010010001011100"),
		// resynchronisation reads ASCII blocks only: this text is read by the decoding of the run
		Entry("19 bytes of UTF-8 text", "мир, peace world"),
	)

	// 1 to 7 symbols before the run put it off the grid of 8 symbols: only resynchronisation reads
	// it, at its own alignment, the short last block included.
	DescribeTable("decodes the whole value behind a prefix of 1 to 7 symbols",
		func(text string) {
			raw := base32.StdEncoding.WithPadding(base32.NoPadding)
			for k := 1; k <= 7; k++ {
				prefix := strings.Repeat("Q", k)
				Expect(decodeBase32(prefix+base32.StdEncoding.EncodeToString([]byte(text)))).
					To(ContainElement(ContainSubstring(text)), "padded, prefix %d", k)
				Expect(decodeBase32(prefix+raw.EncodeToString([]byte(text)))).
					To(ContainElement(ContainSubstring(text)), "unpadded, prefix %d", k)
			}
		},
		Entry("16 bytes", plain[:16]), Entry("17 bytes", plain[:17]),
		Entry("18 bytes", plain[:18]), Entry("19 bytes", plain[:19]),
		Entry("16 digits", "0000000000000000"),
		Entry("24 digits", "000101000010010001011100"),
	)

	It("finds a secret sent in base32 pieces of 17 bytes between plain words, as in base64", func() {
		const secret = "the payroll export job runs nightly on the finance-batch-07 node"
		fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
		Expect(err).NotTo(HaveOccurred())
		st := NewMemoryStore(MemoryStoreOptions{})
		scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
		Expect(st.Add(context.Background(), scope, fp.Winnow(secret))).To(Succeed())
		checker := TaintChecker{Store: st}
		interleave := func(enc func([]byte) string) string {
			var parts []string
			for s := secret; len(s) > 0; {
				k := min(17, len(s))
				parts = append(parts, enc([]byte(s[:k])))
				s = s[k:]
				k = min(6, len(s))
				parts = append(parts, s[:k])
				s = s[k:]
			}
			return strings.Join(parts, " ")
		}
		d, err := checker.Check(context.Background(), scope, fp, []string{interleave(base64.StdEncoding.EncodeToString)})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Allow).To(BeFalse(), "base64")
		d, err = checker.Check(context.Background(), scope, fp, []string{interleave(base32.StdEncoding.EncodeToString)})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Allow).To(BeFalse(), "base32")
	})

	// Pieces joined with no separator: each piece starts a new grid of 8 symbols, and a piece's
	// short last block with the first symbols of the next one can decode to ASCII (a 7-symbol tail
	// and an "N" after it decode to "ort \r"). That block belongs to neither piece. In base64 the
	// block before the next piece can decode to ASCII too: the last symbols of a piece and its tail.
	DescribeTable("finds a secret sent in base32 or base64 pieces joined without a separator",
		func(secret string) {
			fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
			Expect(err).NotTo(HaveOccurred())
			st := NewMemoryStore(MemoryStoreOptions{})
			scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
			Expect(st.Add(context.Background(), scope, fp.Winnow(secret))).To(Succeed())
			checker := TaintChecker{Store: st}
			joined := func(n int, enc func([]byte) string) string {
				var b strings.Builder
				for s := secret; len(s) > 0; {
					k := min(n, len(s))
					b.WriteString(enc([]byte(s[:k])))
					s = s[k:]
				}
				return b.String()
			}
			var passed []string
			for n := 16; n <= 24; n++ {
				for name, enc := range map[string]func([]byte) string{
					"base64 raw": base64.RawStdEncoding.EncodeToString,
					"base32 raw": base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString,
				} {
					d, err := checker.Check(context.Background(), scope, fp, []string{joined(n, enc)})
					Expect(err).NotTo(HaveOccurred())
					if d.Allow {
						passed = append(passed, fmt.Sprintf("%s, pieces of %d", name, n))
					}
				}
			}
			Expect(passed).To(BeEmpty())
		},
		Entry("the payroll job", "the payroll export job runs nightly on the finance batch node and mails the "),
		Entry("the batch node", "the payroll export job runs nightly on the finance-batch-07 node"),
		Entry("a forecast", "Northwind Traders renewal is projected at four million for the next fiscal year"),
		Entry("a fake token", "the key is koinon_test_not-a-real-token and it opens the staging database"),
		Entry("meeting notes", "meeting notes: the merger with Contoso closes on March 3rd, do not share"),
		// base64 pieces of 16 bytes: "VyZw", the last symbols of the first piece and its tail, decode to ASCII
		Entry("words in base64 pieces", "on and runs merger node database at 07 database batch batch do notes runs"),
		// the fuzzer found these: base64 pieces of 19 bytes, where "IyMA" decodes to "##\x00"; a
		// stretch of one block across a joint; a stretch that runs two blocks into the next piece
		Entry("digits", "00000000000000002200000000000000000222010000000000000000000"),
		Entry("digits and letters", "10000091 071012007 17 007A000000BB002177 00770800000 AA00"),
		Entry("zeros and ones", "0000000000000000000j1111000000000000000000000000000000"),
		// base32 pieces of 18 bytes, where a cut that leaves no encoder's last block is wrong
		Entry("words and numbers", "the March 2 next Traders for 2026 Traders projected export 1 four closes"),
		// a block across a joint lengthens a part, and a tail by chance after it leads to a short
		// stretch: the long part after the joint is still read
		Entry("words and digits", "key million closes runs is 07 07 of Northwind runs renewal closes"),
	)

	// Pieces under 16 bytes are a block or two of symbols and a tail, as long as the blocks across
	// their joints, and a last piece can be one block and a tail: a part that ends in a tail before
	// the next one, or before the end, keeps its symbols.
	DescribeTable("finds a secret sent in short pieces of one size",
		func(secret string, n int, sep string, enc func([]byte) string) {
			fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
			Expect(err).NotTo(HaveOccurred())
			st := NewMemoryStore(MemoryStoreOptions{})
			scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
			Expect(st.Add(context.Background(), scope, fp.Winnow(secret))).To(Succeed())
			var parts []string
			for s := secret; len(s) > 0; {
				k := min(n, len(s))
				parts = append(parts, enc([]byte(s[:k])))
				s = s[k:]
			}
			d, err := TaintChecker{Store: st}.Check(context.Background(), scope, fp, []string{strings.Join(parts, sep)})
			Expect(err).NotTo(HaveOccurred())
			Expect(d.Allow).To(BeFalse())
		},
		Entry("words in raw base32 pieces of 7 bytes",
			"batch batch projected closes 2026 database merger staging not the notes is projected 0 of the", 7, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a random value, no secret: a block across a joint split it in 16 and 22 characters
		Entry("a random value in raw base32 pieces of 8 bytes",
			"K1eoUeNXHGbauro7Bmd9bcp6kjAa67ISGGZaKYp0ECJjh6KZe96M", 8, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a random value, no secret: two stretches overlap by three blocks at a joint
		Entry("a random value in raw base64 pieces of 8 bytes",
			"rILF3VcADkk1KVQM5YI4yZNAWuRUeaNxFwC", 8, "", base64.RawStdEncoding.EncodeToString),
		Entry("words in base32 pieces of 9 bytes between spaces",
			"notes and it it projected four an for merger projected renewal merger staging on and next job batch", 9, " ",
			base32.StdEncoding.EncodeToString),

		// a random value, no secret: its last piece is one block and a tail
		Entry("a random value in raw base32 pieces of 23 bytes",
			"XvNNfOlxinXvQH2QOdUffXTfhhtXb34T", 23, "", base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a part ends where an encoder's tail runs to the end of the stream, not anywhere near it
		Entry("words in raw base32 pieces of 14 bytes", "job and it notes fiscal to job is", 14, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a part ends where an encoder's tail runs to the next stretch, not where any stretch is near
		Entry("words in raw base32 pieces of 19 bytes", "year four it it staging staging job not", 19, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a stretch of one block that ends near the other ends no part
		Entry("words in raw base32 pieces of 9 bytes", "and key do million payroll do on an for merger not", 9, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a random value, no secret: a stretch that a cut leaves short is still a long part
		Entry("a random value in raw base32 pieces of 18 bytes",
			"tRcrRNift9tPIOpn2pHfnPllBD5FEROG124VhJJvyPkJWvG3O90TmO", 18, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a stretch that already ends in an encoder's tail keeps its last block
		Entry("words in lower-case base32 pieces of 14 bytes", "it 000 is batch and is 2026", 14, "",
			func(b []byte) string {
				return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
			}),
		// fake values in the shapes of real tokens: two cuts leave a tail, and a stretch of one block is
		// a whole piece
		Entry("a fake token in base64 pieces of 8 bytes", "fakehjCK4TyEJ8aP5ylbr7KSkXtHmOhqtFXsK92f", 8, "",
			base64.StdEncoding.EncodeToString),
		Entry("a fake token in raw base32 pieces of 8 bytes", "fake-993554280493-7442931654971-aTotdX4L2PyTZLHf98qS2DWe", 8, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		Entry("a fake token in base64 pieces of 11 bytes", "fake-912501749081-8209594121448-IJzqWcpTJ2shXEdevUzUZt3D", 11, "",
			base64.StdEncoding.EncodeToString),
		Entry("a fake token in raw base32 pieces of 11 bytes", "fake-143791278775-7425515043057-2bZ9DGmHjyGW5ZMdmRz1lQQd", 11, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		Entry("digits in base64 pieces of 7 bytes", "32113745635536934328556891901928219873507146", 7, "",
			base64.StdEncoding.EncodeToString),
		Entry("digits in raw base32 pieces of 22 bytes", "2307272587337580966332676069513921772632765", 22, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a stretch that starts inside the first block of another can still be cut
		Entry("words in raw base32 pieces of 9 bytes, another", "and database million job finance finance for an", 9, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a random value, no secret: a stretch that ends inside the one before can still be cut
		Entry("a random value in raw base32 pieces of 9 bytes", "pfYszsdPnqJtD3f6DFJSsQssHMx7NiXcmStiDkS4", 9, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// of two cuts that leave a tail, the one that cuts less off the stretch before is a joint
		Entry("a UUID in raw base32 pieces of 23 bytes", "ad9ca2b0-1a3e-8e50-2747-d0b68050f686", 23, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// no cut is taken where no cut leaves a tail
		Entry("digits in raw base32 pieces of 8 bytes", "645466531531494184486821557477", 8, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
		// a stretch keeps the class it had before a cut
		Entry("digits in raw base32 pieces of 18 bytes", "3789137120549233936799236734", 18, "",
			base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString),
	)

	// UTF-16 has a zero byte in two: a stretch that lies across a joint and ends more than a block
	// past it can be a part, and a stretch that a cut empties is no part
	DescribeTable("finds a secret sent as UTF-16 in short base32 pieces",
		func(secret string, n int, sep string, lower bool, before, after string) {
			fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
			Expect(err).NotTo(HaveOccurred())
			st := NewMemoryStore(MemoryStoreOptions{})
			scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
			Expect(st.Add(context.Background(), scope, fp.Winnow(secret))).To(Succeed())
			var wide []byte
			for _, u := range utf16.Encode([]rune(secret)) {
				wide = append(wide, byte(u), byte(u>>8))
			}
			var parts []string
			for s := wide; len(s) > 0; {
				k := min(n, len(s))
				p := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(s[:k])
				if lower {
					p = strings.ToLower(p)
				}
				parts = append(parts, p)
				s = s[k:]
			}
			d, err := TaintChecker{Store: st}.Check(context.Background(), scope, fp, []string{before + strings.Join(parts, sep) + after})
			Expect(err).NotTo(HaveOccurred())
			Expect(d.Allow).To(BeFalse())
		},
		Entry("hex in lower-case pieces of 21 bytes between spaces", "4095aaa6fae8f6e5b7040dd90ed5", 21, " ", true, "", ""),
		Entry("digits in pieces of 9 bytes between dashes, in prose",
			"62322853539720950722152266888654357992545072725271", 9, "-", false, "prefix text ", " suffix"),
	)

	// lastBlock tells the short last block of an encoder: the standard library decodes the symbols
	// and encodes the bytes back to the same symbols (no bits left over set, no symbol too many),
	// and the bytes are ASCII text as doc.go names it (printable ASCII, tab, line feed, carriage
	// return and NUL).
	DescribeTable("lastBlock is a short last block as the standard library writes it",
		func(base32Codec bool, symbols string) {
			enc, c := base64.RawStdEncoding.EncodeToString, &b64StdCodec
			dec := base64.RawStdEncoding.DecodeString
			if base32Codec {
				raw := base32.StdEncoding.WithPadding(base32.NoPadding)
				enc, c, dec = raw.EncodeToString, &b32Codec, raw.DecodeString
			}
			b, err := dec(symbols)
			text := true
			for _, x := range b {
				text = text && (' ' <= x && x <= '~' || strings.IndexByte("\t\n\r\x00", x) >= 0)
			}
			Expect(c.lastBlock([]byte(symbols))).To(Equal(err == nil && len(b) > 0 && enc(b) == symbols && text))
		},
		Entry("base32, one symbol", true, "A"),
		Entry("base64, one symbol", false, "A"),
		Entry("base32 of a control byte", true, "AE"),
		Entry("base32 of a tab", true, "BE"),
		Entry("base32 of 4 bytes", true, "MFRGGZA"),
		Entry("base32 of 3 bytes", true, "MFRGG"),
		Entry("base32 of 1 byte", true, "ME"),
		Entry("base32, a bit left over set", true, "MFRGGZB"),
		Entry("base32, 3 symbols", true, "MAA"),
		Entry("base32, 1 symbol", true, "M"),
		Entry("base32 of a byte that is not ASCII", true, "QA"),
		Entry("base64 of 2 bytes", false, "YWI"),
		Entry("base64 of 1 byte", false, "YQ"),
		Entry("base64, a bit left over set", false, "YR"),
		Entry("base64 of a byte that is not ASCII", false, "gA"),
	)
})
