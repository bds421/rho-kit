package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"io"
	"strings"
)

// secretBytes is the entropy of every token, code and client secret.
const secretBytes = 32

// familyBytes is the entropy of a refresh-token family.
const familyBytes = 16

// NewToken returns a fresh opaque token with prefix (for leak scanners)
// and the hash to store; the token itself is shown once.
func NewToken(random io.Reader, prefix string) (token string, hash []byte, err error) {
	s, err := randomPart(random, secretBytes)
	if err != nil {
		return "", nil, err
	}
	token = prefix + s
	return token, Hash(token), nil
}

func randomPart(random io.Reader, n int) (string, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(random, b); err != nil {
		return "", fmt.Errorf("oauth2 server: random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// newFamily is a fresh refresh-token family.
func newFamily(random io.Reader) (string, error) { return randomPart(random, familyBytes) }

// newRefresh is a fresh refresh token of family:
// <prefix><family>.<secret>.
func newRefresh(random io.Reader, prefix, family string) (string, error) {
	token, _, err := NewToken(random, prefix+family+".")
	return token, err
}

// refreshFamily is the family part of a refresh token; false when the
// token has none (another kind of token, or a malformed one).
func refreshFamily(prefix, token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, prefix)
	if !ok {
		return "", false
	}
	family, secret, ok := strings.Cut(rest, ".")
	if !ok || secret == "" || len(family) != base64.RawURLEncoding.EncodedLen(familyBytes) {
		return "", false
	}
	if _, err := base64.RawURLEncoding.DecodeString(family); err != nil {
		return "", false
	}
	return family, true
}

// Hash is the stored form of a token, code or client secret.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// equalHash compares a presented secret with a stored hash in constant time.
func equalHash(presented string, stored []byte) bool {
	return len(stored) == sha256.Size && subtle.ConstantTimeCompare(Hash(presented), stored) == 1
}

// S256 is the PKCE code challenge of verifier (RFC 7636 section 4.2).
func S256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// verifierChars are the unreserved characters of RFC 7636 section 4.1.
const verifierChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// validVerifier reports whether v is a PKCE verifier of 43 to 128
// unreserved characters.
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !strings.ContainsRune(verifierChars, r) {
			return false
		}
	}
	return true
}

// verifies reports whether verifier matches the stored S256 challenge.
func verifies(verifier, challenge string) bool {
	return validVerifier(verifier) && subtle.ConstantTimeCompare([]byte(S256(verifier)), []byte(challenge)) == 1
}
