// SPDX-License-Identifier: Apache-2.0

package jws_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stateracloud/koinon/internal/jws"
)

// FuzzParsePassport checks that ParsePassport never panics, and that each token it accepts has canonical
// segments: each one is the base64url encoding, with no padding, of what it decodes to. So one header,
// payload and signature have one text only.
func FuzzParsePassport(f *testing.F) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.Fatal(err)
	}
	s, err := jws.NewPassportSigner(k)
	if err != nil {
		f.Fatal(err)
	}
	tok, err := s.Sign([]byte(`{"iss":"https://koinon.example.com","aud":"a","koinon.dev":{"org":"o"}}`))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(tok)
	f.Add(tok + "\n")
	f.Add(strings.Replace(tok, ".", "\r\n.", 1))
	f.Add("eyJhbGciOiJub25lIn0.e30.")
	f.Add("..")
	f.Fuzz(func(t *testing.T, token string) {
		p, err := jws.ParsePassport(token)
		if err != nil {
			if p != nil {
				t.Fatal("a refusal returned a parsed passport")
			}
			return
		}
		parts := strings.Split(token, ".")
		if len(parts) != 3 {
			t.Fatalf("accepted %d parts", len(parts))
		}
		for i, seg := range parts {
			raw, err := base64.RawURLEncoding.DecodeString(seg)
			if err != nil || base64.RawURLEncoding.EncodeToString(raw) != seg {
				t.Fatalf("accepted a segment %d that is not canonical base64url", i)
			}
		}
		if p.KeyID() == "" {
			t.Fatal("accepted a passport with no kid")
		}
		_, _ = p.Verify(&k.PublicKey)
	})
}
