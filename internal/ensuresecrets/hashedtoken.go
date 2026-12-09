// SPDX-License-Identifier: Apache-2.0

package ensuresecrets

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// KindHashedToken is Spec.Kind of a Secret that holds a random 256-bit token as 64 hex characters under
// TokenKey, and its hash under TokenHashKey. The platform probe key of the egress probe route uses it
// (issue #1787): koinon-api mounts only TokenKey, and koinon-gateway mounts only TokenHashKey, so the
// gateway never holds the key. To rotate it, an operator writes a new token and its hash together.
const KindHashedToken = "hashed-token"

// TokenHashKey is the data key that holds the hash of the token of a KindHashedToken Secret: "sha256:"
// and the 64 lowercase hex characters of the SHA-256 of the token (the form of gateway.HashKey).
const TokenHashKey = "token.sha256"

// TokenHash returns the TokenHashKey value of a token.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// newHashedTokenData returns the data of a new KindHashedToken Secret.
func newHashedTokenData() (map[string][]byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("generate a key: %w", err)
	}
	t := hex.EncodeToString(b)
	return map[string][]byte{TokenKey: []byte(t), TokenHashKey: []byte(TokenHash(t))}, nil
}

// checkHashedTokenData checks a kept KindHashedToken Secret: the token is a header-safe token of at
// least 32 characters, and TokenHashKey holds its hash. An error names the keys, never a value.
func checkHashedTokenData(data map[string][]byte) error {
	t := strings.TrimSpace(string(data[TokenKey]))
	if len(t) < 32 || !bearerRE.MatchString(t) {
		return fmt.Errorf("its %q key is not a token of at least 32 characters", TokenKey)
	}
	if strings.TrimSpace(string(data[TokenHashKey])) != TokenHash(t) {
		return fmt.Errorf("its %q key is not the hash of its %q key (sha256:<64 lowercase hex characters>)", TokenHashKey, TokenKey)
	}
	return nil
}
