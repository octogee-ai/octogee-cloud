package store

import (
	"encoding/hex"
	"testing"
)

func TestCredentialEncryptDecryptAndNodeWireCompatibility(t *testing.T) {
	key, _ := hex.DecodeString("4242424242424242424242424242424242424242424242424242424242424242")
	iv, _ := hex.DecodeString("111111111111111111111111")
	ciphertext, _ := hex.DecodeString("de0a06630cb8ad5459ff0ad217ad82f4494067cd706be3")
	tag, _ := hex.DecodeString("3b7eacf457b891480cad370b754ab062")

	plain, err := DecryptCredential(key, "u_compat", "user-chat-token", ciphertext, iv, tag)
	if err != nil {
		t.Fatalf("failed to decrypt Node.js AES-256-GCM vector: %v", err)
	}
	if plain != "mm-pat-secret-value-123" {
		t.Fatalf("unexpected decrypted value: %q", plain)
	}

	if _, err := DecryptCredential(key, "u_other", "user-chat-token", ciphertext, iv, tag); err == nil {
		t.Fatalf("expected AAD mismatch error for wrong uid")
	}
	if _, err := DecryptCredential(key, "u_compat", "agent-chat-token", ciphertext, iv, tag); err == nil {
		t.Fatalf("expected AAD mismatch error for wrong name")
	}

	ct2, iv2, tag2, err := EncryptCredential(key, "u_go", "agent-chat-token", "pat-secret-go")
	if err != nil {
		t.Fatalf("EncryptCredential failed: %v", err)
	}
	if len(iv2) != 12 || len(tag2) != 16 {
		t.Fatalf("unexpected iv/tag sizes: %d/%d", len(iv2), len(tag2))
	}
	roundtrip, err := DecryptCredential(key, "u_go", "agent-chat-token", ct2, iv2, tag2)
	if err != nil || roundtrip != "pat-secret-go" {
		t.Fatalf("roundtrip failed: %q, err=%v", roundtrip, err)
	}
}
