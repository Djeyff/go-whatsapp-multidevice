package utils

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SecretSHA10 returns the first 10 hex characters of the SHA-256 digest of a
// secret, or "" when the secret is empty. It lets webhook secrets be correlated
// across audit logs and API responses without ever exposing the value itself.
func SecretSHA10(secret string) string {
	if strings.TrimSpace(secret) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:10]
}
