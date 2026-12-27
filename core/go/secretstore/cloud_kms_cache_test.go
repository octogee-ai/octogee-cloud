package secretstore

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func cachingKMS(t *testing.T, respond func(call int32, w http.ResponseWriter)) (*cloudKMSEncryptor, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond(calls.Add(1), w)
	}))
	t.Cleanup(server.Close)
	e, err := NewCloudKMSEncryptor("projects/example-test/locations/global/keyRings/platform/cryptoKeys/user-secrets")
	if err != nil {
		t.Fatal(err)
	}
	kms := e.(*cloudKMSEncryptor)
	kms.client = NewGCPSecretManagerStore(GCPSecretManagerOptions{BaseURL: server.URL + "/v1", TokenProvider: func(context.Context) (string, error) { return "fixture", nil }})
	return kms, calls
}

func openOK(t *testing.T, e *cloudKMSEncryptor, ciphertext, secretContext, want string) {
	t.Helper()
	opened, err := e.Open(t.Context(), ciphertext, secretContext)
	if err != nil || opened.Plaintext != want {
		t.Fatalf("open %s = %q, %v; want %q", ciphertext, opened.Plaintext, err, want)
	}
}

func TestCloudKMSOpenReusesADecryptedValueForTheSameCiphertextAndContext(t *testing.T) {
	e, calls := cachingKMS(t, func(call int32, w http.ResponseWriter) {
		fmt.Fprintf(w, `{"plaintext":"%s"}`, []string{"", "dG9rZW4tMQ==", "dG9rZW4tMg==", "dG9rZW4tMw=="}[call])
	})
	openOK(t, e, "kmsaad:v1:YWJj", "user_secrets:user-a:chat", "token-1")
	openOK(t, e, "kmsaad:v1:YWJj", "user_secrets:user-a:chat", "token-1")
	if plaintext, err := e.Decrypt(t.Context(), "kmsaad:v1:YWJj", "user_secrets:user-a:chat"); err != nil || plaintext != "token-1" {
		t.Fatalf("decrypt = %q, %v", plaintext, err)
	}
	openOK(t, e, "kmsaad:v1:YWJj", "user_secrets:user-b:chat", "token-2")
	openOK(t, e, "kmsaad:v1:ZGVm", "user_secrets:user-a:chat", "token-3")
	if got := calls.Load(); got != 3 {
		t.Fatalf("KMS decrypt calls = %d, want 3", got)
	}
}

func TestCloudKMSOpenKeepsTheStaleFlagOfACachedLegacyValue(t *testing.T) {
	e, calls := cachingKMS(t, func(_ int32, w http.ResponseWriter) { w.Write([]byte(`{"plaintext":"dG9rZW4="}`)) })
	for range 2 {
		opened, err := e.Open(t.Context(), "YWJj", "user_secrets:user-a:chat")
		if err != nil || !opened.Stale {
			t.Fatalf("open = %+v, %v; want a stale legacy value", opened, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("KMS decrypt calls = %d, want 1", got)
	}
}

func TestCloudKMSOpenNeverCachesAFailure(t *testing.T) {
	e, calls := cachingKMS(t, func(call int32, w http.ResponseWriter) {
		if call == 1 {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		w.Write([]byte(`{"plaintext":"dG9rZW4="}`))
	})
	if _, err := e.Open(t.Context(), "YWJj", ""); err == nil {
		t.Fatal("expected the refused decrypt to fail")
	}
	openOK(t, e, "YWJj", "", "token")
	if got := calls.Load(); got != 2 {
		t.Fatalf("KMS decrypt calls = %d, want 2", got)
	}
}

func TestCloudKMSOpenDecryptsAgainOnceACachedValueExpires(t *testing.T) {
	e, calls := cachingKMS(t, func(_ int32, w http.ResponseWriter) { w.Write([]byte(`{"plaintext":"dG9rZW4="}`)) })
	now := time.Unix(1_800_000_000, 0)
	e.cache.now = func() time.Time { return now }
	openOK(t, e, "YWJj", "", "token")
	now = now.Add(decryptedSecretTTL - time.Second)
	openOK(t, e, "YWJj", "", "token")
	now = now.Add(2 * time.Second)
	openOK(t, e, "YWJj", "", "token")
	if got := calls.Load(); got != 2 {
		t.Fatalf("KMS decrypt calls = %d, want 2", got)
	}
}

func TestDecryptedSecretCacheStaysWithinItsLimit(t *testing.T) {
	cache := newDecryptedSecretCache()
	for i := range maxDecryptedSecrets + 10 {
		cache.put(fmt.Sprintf("ciphertext-%d", i), "", DecryptedSecret{Plaintext: "token"})
	}
	if got := len(cache.entries); got > maxDecryptedSecrets {
		t.Fatalf("cache holds %d entries, want at most %d", got, maxDecryptedSecrets)
	}
	if opened, ok := cache.get(fmt.Sprintf("ciphertext-%d", maxDecryptedSecrets+9), ""); !ok || opened.Plaintext != "token" {
		t.Fatal("the newest value was not kept")
	}
}
