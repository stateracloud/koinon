// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// These specs sign with a real key and run the real gpgv: the cases of the old bash test that a fake verify
// function cannot see (the verdict of gpgv itself, and which text it writes out). The key is made here, in a
// temporary GNUPGHOME; the fake tree of run_test.go is signed with it. They skip without gpg, gpgv and a gpg
// agent (a sandbox may deny its socket) unless KOINON_REQUIRE lists gpg, gpgv and gpg-agent (CI does).
var _ = Describe("the signature of the InRelease with a real key (gpg and gpgv)", Ordered, func() {
	var gnupg, keyring, fpr string

	// gpg runs gpg in the test home; an error is returned, so that the key can be made inside a requirement.
	gpg := func(stdin string, args ...string) (string, error) {
		c := exec.Command("gpg", append([]string{"--batch", "--quiet", "--pinentry-mode", "loopback", "--passphrase", ""}, args...)...) //nolint:gosec // fixed arguments, a test key
		c.Env = append(os.Environ(), "GNUPGHOME="+gnupg)
		c.Stdin = strings.NewReader(stdin)
		out, err := c.Output()
		return string(out), err
	}
	mustGPG := func(stdin string, args ...string) string {
		out, err := gpg(stdin, args...)
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return out
	}

	// makeKey is the requirement "gpg-agent": gpg can start its agent and make a key. A sandbox that denies the
	// socket of the agent does not meet it, and the specs skip there unless KOINON_REQUIRE lists it.
	makeKey := func() error {
		var err error
		// A short path: the socket of gpg-agent lives below GNUPGHOME and has a length limit.
		if gnupg, err = os.MkdirTemp("", "gpg"); err != nil {
			return err
		}
		if err = os.Chmod(gnupg, 0o700); err != nil {
			return err
		}
		DeferCleanup(func() {
			k := exec.Command("gpgconf", "--kill", "gpg-agent") //nolint:gosec // fixed arguments
			k.Env = append(os.Environ(), "GNUPGHOME="+gnupg)
			_ = k.Run()
			_ = os.RemoveAll(gnupg)
		})
		if _, err = gpg("", "--quick-generate-key", "koinon test <test@example.invalid>", "ed25519", "sign", "never"); err != nil {
			return err
		}
		keyring = filepath.Join(gnupg, "test-keyring.gpg")
		out, err := gpg("", "--export")
		if err != nil {
			return err
		}
		if err = os.WriteFile(keyring, []byte(out), 0o600); err != nil {
			return err
		}
		colons, err := gpg("", "--with-colons", "--fingerprint")
		if err != nil {
			return err
		}
		for _, line := range strings.Split(colons, "\n") {
			if f := strings.Split(line, ":"); f[0] == "fpr" && fpr == "" {
				fpr = f[9]
			}
		}
		return nil
	}

	BeforeAll(func() {
		testenv.Require(testenv.Binary("gpg"), testenv.Binary("gpgv"), testenv.Check("gpg-agent", makeKey))
		Expect(fpr).To(HaveLen(40))
	})

	// sign replaces the fake armor of an InRelease of run_test.go by a real clearsigned file of the same text.
	sign := func(fake []byte) []byte {
		text := strings.TrimPrefix(string(fake), "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n")
		text = strings.TrimSuffix(text, "-----BEGIN PGP SIGNATURE-----\n")
		return []byte(mustGPG(text, "--clearsign"))
	}
	signedHarness := func() *harness {
		h := newHarness()
		for name, data := range h.repo.files {
			if strings.HasSuffix(name, "/InRelease") {
				h.repo.files[name] = sign(data)
			}
		}
		h.verify = gpgvVerify
		return h
	}
	check := func(h *harness, extra ...string) int {
		return h.run(append(append(h.common(), "--check", "--keyring", keyring), extra...)...)
	}

	It("gpgvVerify returns the signed text and a VALIDSIG line for the key", func() {
		signed := sign([]byte("-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nOrigin: Ubuntu\nSuite: noble\nSHA256:\n-----BEGIN PGP SIGNATURE-----\n"))
		release, status, _, err := gpgvVerify(context.Background(), keyring, signed)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(release)).To(ContainSubstring("Suite: noble"))
		Expect(signedByPinned(status, []string{fpr})).To(BeTrue())
		Expect(signedByPinned(status, []string{strings.Repeat("0", 40)})).To(BeFalse())
	})

	It("a signed InRelease verifies, and --no-gpg is not announced", func() {
		h := signedHarness()
		Expect(check(h, "--signer", fpr)).To(Equal(10), h.out.String())
		Expect(h.out.String()).NotTo(ContainSubstring("NOT verified"))
	})

	It("a valid signature from a key that is not pinned fails (the default pins are the Ubuntu archive keys)", func() {
		h := signedHarness()
		Expect(check(h)).To(Equal(1))
		Expect(h.out.String()).To(ContainSubstring("is not signed by a pinned Ubuntu archive key"))
	})

	It("an explicit pin of another key fails too", func() {
		h := signedHarness()
		Expect(check(h, "--signer", strings.Repeat("0", 40))).To(Equal(1))
	})

	It("a tampered InRelease fails and names the suite", func() {
		h := signedHarness()
		name := newSnap + "/dists/noble-security/InRelease"
		h.repo.files[name] = []byte(strings.Replace(string(h.repo.files[name]), "Suite: noble-security", "Suite: noble-securitx", 1))
		Expect(check(h, "--signer", fpr)).To(Equal(1))
		Expect(h.out.String()).To(ContainSubstring("InRelease of noble-security does not verify"))
	})

	It("an unsigned SHA256 list before the signed block is ignored: gpgv still accepts the file, the signed hash is the one checked", func() {
		h := signedHarness()
		name := newSnap + "/dists/noble-security/InRelease"
		pk := newSnap + "/dists/noble-security/main/binary-amd64/Packages.gz"
		h.repo.files[pk] = gz("\nPackage: git\nVersion: 1:2.43.0-1ubuntu7.9\nArchitecture: amd64\n")
		forged := " " + sum(h.repo.files[pk]) + " 99 main/binary-amd64/Packages.gz\n"
		prepended := []byte("SHA256:\n" + forged + string(h.repo.files[name]))
		_, _, _, err := gpgvVerify(context.Background(), keyring, prepended)
		Expect(err).NotTo(HaveOccurred(), "gpgv must accept text before the signed block; else this spec no longer tests the parser")
		h.repo.files[name] = prepended
		Expect(check(h, "--signer", fpr)).To(Equal(1))
		Expect(h.out.String()).To(ContainSubstring("main/binary-amd64/Packages.gz SHA256"))
	})

	It("a signed InRelease of another suite in the place of this one fails and names the suite", func() {
		h := signedHarness()
		h.repo.files[newSnap+"/dists/noble-updates/InRelease"] = h.repo.files[newSnap+"/dists/noble/InRelease"]
		Expect(check(h, "--signer", fpr)).To(Equal(1))
		Expect(h.out.String()).To(ContainSubstring("InRelease of noble-updates says Suite 'noble', not 'noble-updates'"))
	})
})
