// Package secret encrypts small values (e.g. secret header values) at rest
// with AES-256-GCM, and generates and hashes bearer tokens.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const prefix = "enc:v1:"

// Box encrypts and decrypts values with a single key.
type Box struct {
	aead  cipher.AEAD
	keyID string
}

// KeyID is a short, non-reversible fingerprint of the key. It changes when
// the key changes, so caches of decrypted data can be invalidated.
func (b *Box) KeyID() string { return b.keyID }

// NewBox builds a Box from a base64-encoded 32-byte key.
func NewBox(b64Key string) (*Box, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64Key))
	if err != nil {
		return nil, fmt.Errorf("secret key is not valid base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("secret key must be 32 bytes, got %d (generate with: openssl rand -base64 32)", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(append([]byte("signal-key-id\x00"), key...))
	return &Box{aead: aead, keyID: hex.EncodeToString(id[:8])}, nil
}

// IsEncrypted reports whether s looks like a value produced by Encrypt.
func IsEncrypted(s string) bool { return strings.HasPrefix(s, prefix) }

// Encrypt seals plaintext. The result is safe to store as text.
func (b *Box) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return prefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt opens a value produced by Encrypt.
func (b *Box) Decrypt(s string) (string, error) {
	if !IsEncrypted(s) {
		return "", errors.New("value is not encrypted")
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(s, prefix))
	if err != nil {
		return "", fmt.Errorf("decoding encrypted value: %w", err)
	}
	ns := b.aead.NonceSize()
	if len(raw) < ns {
		return "", errors.New("encrypted value is truncated")
	}
	pt, err := b.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", errors.New("decrypting value failed (wrong SIGNAL_SECRET_KEY?)")
	}
	return string(pt), nil
}

// NewToken returns a random bearer token with the given prefix, e.g. "sig_agent_".
func NewToken(prefix string) string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// HashToken returns the SHA-256 of a token. Tokens are high-entropy, so a
// fast hash is appropriate; only hashes are stored.
func HashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}
