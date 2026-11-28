package secret

import (
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestBoxRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	b, err := NewBox(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := b.Encrypt("Bearer abc123")
	if err != nil {
		t.Fatal(err)
	}
	if !IsEncrypted(enc) || enc == "Bearer abc123" {
		t.Fatalf("not encrypted: %s", enc)
	}
	dec, err := b.Decrypt(enc)
	if err != nil || dec != "Bearer abc123" {
		t.Fatalf("round trip failed: %q %v", dec, err)
	}

	other := make([]byte, 32)
	rand.Read(other)
	b2, _ := NewBox(base64.StdEncoding.EncodeToString(other))
	if _, err := b2.Decrypt(enc); err == nil {
		t.Fatal("decrypt with wrong key should fail")
	}
	if _, err := NewBox("c2hvcnQ="); err == nil {
		t.Fatal("short key should be rejected")
	}
}
