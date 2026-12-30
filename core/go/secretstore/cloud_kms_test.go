package secretstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeKMSServer struct {
	t            *testing.T
	expectedKey  string
	masterKey    []byte
	encryptCalls atomic.Int32
	decryptCalls atomic.Int32
	failNext     atomic.Bool
}

func newFakeKMSServer(t *testing.T, expectedKey string) *fakeKMSServer {
	t.Helper()
	mk := make([]byte, 32)
	for i := range mk {
		mk[i] = byte(0xA0 + i)
	}
	return &fakeKMSServer{
		t:           t,
		expectedKey: expectedKey,
		masterKey:   mk,
	}
}

func (s *fakeKMSServer) sealDirect(plaintext []byte, aad string) []byte {
	s.t.Helper()
	block, err := aes.NewCipher(s.masterKey)
	if err != nil {
		s.t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		s.t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		s.t.Fatal(err)
	}
	sealed := gcm.Seal(nil, nonce, plaintext, []byte(aad))
	return append(nonce, sealed...)
}

func (s *fakeKMSServer) openDirect(blob []byte, aad string) ([]byte, error) {
	block, err := aes.NewCipher(s.masterKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(blob) <= gcm.NonceSize() {
		return nil, fmt.Errorf("short kms ciphertext")
	}
	return gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], []byte(aad))
}

func (s *fakeKMSServer) client() *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture" {
				rec.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(rec, `{"error":"unauthorized"}`)
				return rec.Result(), nil
			}
			var req map[string][]byte
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				rec.WriteHeader(http.StatusBadRequest)
				return rec.Result(), nil
			}
			aad := string(req["additionalAuthenticatedData"])
			switch r.URL.Path {
			case "/v1/" + s.expectedKey + ":encrypt":
				s.encryptCalls.Add(1)
				if s.failNext.Swap(false) {
					rec.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(rec, `{"error":"denied"}`)
					return rec.Result(), nil
				}
				pt := req["plaintext"]
				if len(pt) != 32 {
					s.t.Errorf("envelope KMS :encrypt expected 32-byte DEK, got %d bytes", len(pt))
				}
				ct := s.sealDirect(pt, aad)
				_, _ = fmt.Fprintf(rec, `{"ciphertext":%q}`, base64.StdEncoding.EncodeToString(ct))
			case "/v1/" + s.expectedKey + ":decrypt":
				s.decryptCalls.Add(1)
				if s.failNext.Swap(false) {
					rec.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(rec, `{"error":"denied"}`)
					return rec.Result(), nil
				}
				pt, err := s.openDirect(req["ciphertext"], aad)
				if err != nil {
					rec.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(rec, `{"error":"kms decrypt failed"}`)
					return rec.Result(), nil
				}
				_, _ = fmt.Fprintf(rec, `{"plaintext":%q}`, base64.StdEncoding.EncodeToString(pt))
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}
}

func TestCloudKMSEnvelopeDEKCanonicalAADAndLegacyRotation(t *testing.T) {
	const keyName = "projects/example-test/locations/global/keyRings/platform/cryptoKeys/user-secrets"
	const otherKeyName = "projects/example-test/locations/global/keyRings/platform/cryptoKeys/other-secrets"

	if _, err := NewCloudKMSEncryptor("invalid-kms-name"); err == nil {
		t.Fatal("expected invalid KMS key name rejection")
	}

	// 1. Canonical length-prefixed v2 AAD prevents delimiter-collision transplants.
	aad1, err := CanonicalEncryptionAAD("u1:connector", "github", "access_token")
	if err != nil {
		t.Fatalf("CanonicalEncryptionAAD 1: %v", err)
	}
	aad2, err := CanonicalEncryptionAAD("u1", "connector:github", "access_token")
	if err != nil {
		t.Fatalf("CanonicalEncryptionAAD 2: %v", err)
	}
	if aad1 == aad2 || !strings.HasPrefix(aad1, "v2:") {
		t.Fatalf("expected collision-free canonical v2 AAD, got %q vs %q", aad1, aad2)
	}
	for _, bad := range [][3]string{{"", "github", "tok"}, {"u1", "", "tok"}, {"u1", "github", ""}} {
		if _, err := CanonicalEncryptionAAD(bad[0], bad[1], bad[2]); err == nil {
			t.Fatalf("expected empty component rejection for %v", bad)
		}
	}

	kms := newFakeKMSServer(t, keyName)
	now := time.Unix(1_800_000_000, 0)
	rootKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))
	fallbackEnc, err := NewRootKeyEncryptor(rootKey)
	if err != nil {
		t.Fatal(err)
	}

	enc, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Fallback:      fallbackEnc,
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewCloudKMSEncryptorWithOptions: %v", err)
	}
	if closer, ok := enc.(io.Closer); ok {
		t.Cleanup(func() { _ = closer.Close() })
	}

	// 2. Multi-tenant batch encryption reuses the cached 5-minute DEK (1 KMS :encrypt call, 0 :decrypt calls).
	const batchCount = 25
	ciphertexts := make([]string, batchCount)
	aads := make([]string, batchCount)
	for i := range batchCount {
		aad, err := CanonicalEncryptionAAD(fmt.Sprintf("tenant-%d", i%5), "connector:github", fmt.Sprintf("secret-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		aads[i] = aad
		ct, err := enc.Encrypt(t.Context(), fmt.Sprintf("super-secret-value-%d", i), aad)
		if err != nil {
			t.Fatalf("Encrypt %d: %v", i, err)
		}
		if !strings.HasPrefix(ct, "kmsdek:v2:") {
			t.Fatalf("expected kmsdek:v2: prefix, got %q", ct)
		}
		ciphertexts[i] = ct
	}
	if got := kms.encryptCalls.Load(); got != 1 {
		t.Fatalf("expected 1 KMS :encrypt call for %d secrets within 5m window, got %d", batchCount, got)
	}

	// Distinct IVs produce distinct ciphertexts even for identical plaintext + AAD.
	dup1, err := enc.Encrypt(t.Context(), "same-secret", aad1)
	if err != nil {
		t.Fatal(err)
	}
	dup2, err := enc.Encrypt(t.Context(), "same-secret", aad1)
	if err != nil {
		t.Fatal(err)
	}
	if dup1 == dup2 {
		t.Fatal("expected distinct random nonces per Encrypt call")
	}

	// 3. Cold-cache replica unwraps the shared DEK once (1 KMS :decrypt call) and opens all 25 secrets locally.
	replica, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Clock:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range batchCount {
		opened, err := replica.Open(t.Context(), ciphertexts[i], aads[i])
		if err != nil || opened.Plaintext != fmt.Sprintf("super-secret-value-%d", i) || opened.Stale {
			t.Fatalf("replica Open %d = %+v, err=%v", i, opened, err)
		}
	}
	if got := kms.decryptCalls.Load(); got != 1 {
		t.Fatalf("expected 1 KMS :decrypt call across %d envelope ciphertexts on cold replica, got %d", batchCount, got)
	}

	// 4. Cross-tenant transplant, missing AAD, delimiter-collision AAD, wrong KMS key name, and ciphertext tampering fail closed.
	if _, err := replica.Open(t.Context(), dup1, ""); err == nil {
		t.Fatal("expected contextual kmsdek:v2: ciphertext to reject empty context")
	}
	if _, err := replica.Open(t.Context(), dup1, aad2); err == nil {
		t.Fatal("expected canonical AAD delimiter collision attempt to fail authentication")
	}
	if _, err := replica.Open(t.Context(), ciphertexts[0], aads[1]); err == nil {
		t.Fatal("expected cross-tenant AAD transplant to fail authentication")
	}
	flipped := dup1[:len(dup1)-4] + "AAAA"
	if dup1[len(dup1)-4:] == "AAAA" {
		flipped = dup1[:len(dup1)-4] + "BBBB"
	}
	if _, err := replica.Decrypt(t.Context(), flipped, aad1); err == nil {
		t.Fatal("expected tampered GCM payload to fail")
	}
	otherKMS := newFakeKMSServer(t, otherKeyName)
	otherKMS.masterKey = kms.masterKey
	wrongKeyEnc, err := NewCloudKMSEncryptorWithOptions(otherKeyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    otherKMS.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrongKeyEnc.Decrypt(t.Context(), dup1, aad1); err == nil {
		t.Fatal("expected ciphertext bound to keyName to reject decryption under another KMS key resource")
	}

	// 5. Uncontextual Encrypt ("") round-trips and marks Stale=true when opened with a context.
	uncontextual, err := enc.Encrypt(t.Context(), "uncontextual-val", "")
	if err != nil {
		t.Fatalf("uncontextual Encrypt: %v", err)
	}
	if opened, err := replica.Open(t.Context(), uncontextual, ""); err != nil || opened.Plaintext != "uncontextual-val" || opened.Stale {
		t.Fatalf("uncontextual Open empty ctx = %+v, err=%v", opened, err)
	}
	if opened, err := replica.Open(t.Context(), uncontextual, aad1); err != nil || opened.Plaintext != "uncontextual-val" || !opened.Stale {
		t.Fatalf("uncontextual Open with ctx = %+v, err=%v; want Stale=true", opened, err)
	}

	// 6. Seamless backward-compatible decryption of legacy kmsaad:v1:, raw KMS v0, and aes256gcm:v1/v2 fallback payloads!
	legacyV1Raw := kms.sealDirect([]byte("legacy-kms-aad-v1"), "user_secrets:u1:chat")
	legacyKMSV1 := "kmsaad:v1:" + base64.StdEncoding.EncodeToString(legacyV1Raw)
	openedKMSV1, err := enc.Open(t.Context(), legacyKMSV1, "user_secrets:u1:chat")
	if err != nil || openedKMSV1.Plaintext != "legacy-kms-aad-v1" || !openedKMSV1.Stale {
		t.Fatalf("legacy kmsaad:v1: Open = %+v, err=%v; want Stale=true", openedKMSV1, err)
	}
	if _, err := enc.Open(t.Context(), legacyKMSV1, ""); err == nil {
		t.Fatal("expected legacy kmsaad:v1: without context to fail")
	}
	if _, err := enc.Open(t.Context(), legacyKMSV1, "user_secrets:u2:chat"); err == nil {
		t.Fatal("expected legacy kmsaad:v1: with wrong tenant context to fail")
	}

	legacyDirect := base64.StdEncoding.EncodeToString(kms.sealDirect([]byte("legacy-direct-kms"), ""))
	openedDirect, err := enc.Open(t.Context(), legacyDirect, "user_secrets:u1:chat")
	if err != nil || openedDirect.Plaintext != "legacy-direct-kms" || !openedDirect.Stale {
		t.Fatalf("legacy direct KMS Open = %+v, err=%v; want Stale=true", openedDirect, err)
	}

	legacyRootV2, err := fallbackEnc.Encrypt(t.Context(), "legacy-root-v2", "user_secrets:u1:chat")
	if err != nil {
		t.Fatal(err)
	}
	openedRootV2, err := enc.Open(t.Context(), legacyRootV2, "user_secrets:u1:chat")
	if err != nil || openedRootV2.Plaintext != "legacy-root-v2" || !openedRootV2.Stale {
		t.Fatalf("fallback root-key v2 Open = %+v, err=%v; want Stale=true", openedRootV2, err)
	}
	if _, err := enc.Open(t.Context(), legacyRootV2, "user_secrets:u2:chat"); err == nil {
		t.Fatal("fallback root-key v2 must still enforce AAD")
	}

	for _, bad := range []string{"", "kmsdek:v2:", "kmsdek:v2:abc", "kmsdek:v2:YWJj.ZGVm", "bad!", strings.Repeat("?", 8)} {
		if _, err := enc.Decrypt(t.Context(), bad, aad1); err == nil {
			t.Errorf("accepted malformed ciphertext %q", bad)
		}
	}
}
