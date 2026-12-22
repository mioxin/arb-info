package access

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// Secret kinds carry a prefix, so leak scanners and the qa-access check
// recognise them.
const (
	InvitationPrefix = "arbi_"
	SessionPrefix    = "arbs_"
	KeyPrefix        = "arbk_"
	BindingPrefix    = "arbt_" // Telegram binding links (internal/notify/notifyapi)
)

// secretBytes is the entropy of every token: 256 bits, so a fast hash is a
// sufficient verifier.
const secretBytes = 32

// NewSecret returns a fresh prefixed token and its SHA-256 verifier.
func NewSecret(prefix string) (string, []byte) {
	b := make([]byte, secretBytes)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	token := prefix + base64.RawURLEncoding.EncodeToString(b)
	return token, hashSecret(token)
}

func hashSecret(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// secretHash validates the shape of a presented token and returns its
// verifier; ok is false for anything that cannot be a token of this kind,
// which spares the database lookup.
func secretHash(prefix, token string) ([]byte, bool) {
	body, found := strings.CutPrefix(token, prefix)
	if !found || len(body) != base64.RawURLEncoding.EncodedLen(secretBytes) {
		return nil, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(body); err != nil {
		return nil, false
	}
	return hashSecret(token), true
}
