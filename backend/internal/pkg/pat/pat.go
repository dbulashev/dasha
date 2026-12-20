// Package pat generates and hashes personal access tokens. Only the SHA-256 is
// stored and lookups match on it: the secret is high-entropy, so no constant-time
// compare is needed.
package pat

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// Prefix tags every personal access token so leaked secrets are greppable by
// secret scanners and recognisable in incident triage.
const Prefix = "dasha_pat_"

const (
	bodyBytes    = 32 // random entropy of the secret body
	displayChars = 6  // chars of the body kept as a non-secret display prefix
)

func Generate() (secret string, hash []byte, display string, err error) {
	b := make([]byte, bodyBytes)
	if _, e := rand.Read(b); e != nil {
		return "", nil, "", fmt.Errorf("pat: random: %w", e)
	}

	body := base64.RawURLEncoding.EncodeToString(b)
	secret = Prefix + body

	n := min(len(body), displayChars)

	return secret, Hash(secret), Prefix + body[:n], nil
}

func Hash(secret string) []byte {
	// A 256-bit crypto/rand token, not a password: a slow KDF adds latency, not
	// safety. CodeQL's password-hashing heuristic is a false positive.
	h := sha256.Sum256([]byte(secret)) // codeql[go/weak-sensitive-data-hashing]

	return h[:]
}
