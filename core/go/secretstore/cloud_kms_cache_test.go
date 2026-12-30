package secretstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"
)

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func TestCloudKMSDEKCacheFiveMinuteTTLBoundedEvictionAndExplicitZeroing(t *testing.T) {
	const keyName = "projects/example-test/locations/global/keyRings/platform/cryptoKeys/user-secrets"
	kms := newFakeKMSServer(t, keyName)
	now := time.Unix(1_800_000_000, 0)

	const maxCached = 4
	encIface, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Clock:         func() time.Time { return now },
		MaxCachedDEKs: maxCached,
	})
	if err != nil {
		t.Fatal(err)
	}
	enc := encIface.(*cloudKMSEncryptor)

	aad, err := CanonicalEncryptionAAD("u1", "connector:google", "refresh_token")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Encrypt populates a 32-byte active DEK with 5-minute TTL.
	ct1, err := enc.Encrypt(t.Context(), "token-1", aad)
	if err != nil {
		t.Fatal(err)
	}
	activeSlice1 := enc.activeDEK
	if len(activeSlice1) != 32 || allZero(activeSlice1) {
		t.Fatalf("expected non-zero 32-byte active DEK, got len=%d", len(activeSlice1))
	}

	// 1ns before 5-minute expiry, Encrypt still reuses activeSlice1 with zero extra KMS calls.
	now = now.Add(5*time.Minute - time.Nanosecond)
	if _, err := enc.Encrypt(t.Context(), "token-2", aad); err != nil {
		t.Fatal(err)
	}
	if got := kms.encryptCalls.Load(); got != 1 {
		t.Fatalf("expected 1 KMS :encrypt call before 5m expiry, got %d", got)
	}

	// Advancing to 5 minutes rotates active DEK AND explicitly zeroes the old activeSlice1 backing bytes!
	now = now.Add(time.Nanosecond)
	ctAfterRotate, err := enc.Encrypt(t.Context(), "token-3", aad)
	if err != nil {
		t.Fatal(err)
	}
	if got := kms.encryptCalls.Load(); got != 2 {
		t.Fatalf("expected 2nd KMS :encrypt call after 5m TTL expiry, got %d", got)
	}
	if !allZero(activeSlice1) {
		t.Fatalf("expected expired active DEK slice to be explicitly zeroed on rotation, got %x", activeSlice1)
	}

	// 2. Unwrap cache: failed KMS :decrypt is never cached; valid unwrap is cached for 5m and zeroed on expiry.
	readerIface, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Clock:         func() time.Time { return now },
		MaxCachedDEKs: maxCached,
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := readerIface.(*cloudKMSEncryptor)

	kms.failNext.Store(true)
	if _, err := reader.Decrypt(t.Context(), ct1, aad); err == nil {
		t.Fatal("expected refused KMS unwrap to fail")
	}
	if got, err := reader.Decrypt(t.Context(), ct1, aad); err != nil || got != "token-1" {
		t.Fatalf("Decrypt after transient failure = %q, err=%v", got, err)
	}
	if got := kms.decryptCalls.Load(); got != 2 {
		t.Fatalf("expected 2 KMS :decrypt calls (1 failed + 1 succeeded), got %d", got)
	}

	// Capture backing []byte slice inside unwrap cache to verify zeroing upon 5-minute TTL expiry.
	var cachedUnwrapSlice []byte
	for _, entry := range reader.dekCache.entries {
		cachedUnwrapSlice = entry.dek
	}
	if len(cachedUnwrapSlice) != 32 || allZero(cachedUnwrapSlice) {
		t.Fatalf("expected cached 32-byte unwrap DEK, got len=%d", len(cachedUnwrapSlice))
	}

	// Second read before 5m hits cache (no new KMS :decrypt call).
	now = now.Add(5*time.Minute - time.Second)
	if got, err := reader.Decrypt(t.Context(), ct1, aad); err != nil || got != "token-1" {
		t.Fatalf("cached Decrypt = %q, err=%v", got, err)
	}
	if got := kms.decryptCalls.Load(); got != 2 {
		t.Fatalf("expected cached unwrap reuse (2 calls), got %d", got)
	}

	// Advance past 5m TTL: expired unwrap entry is evicted, zeroed, and re-fetched from KMS.
	now = now.Add(2 * time.Second)
	if got, err := reader.Decrypt(t.Context(), ct1, aad); err != nil || got != "token-1" {
		t.Fatalf("post-expiry Decrypt = %q, err=%v", got, err)
	}
	if got := kms.decryptCalls.Load(); got != 3 {
		t.Fatalf("expected re-unwrap after 5m TTL expiry (3 calls), got %d", got)
	}
	if !allZero(cachedUnwrapSlice) {
		t.Fatalf("expected expired unwrap cache DEK slice to be explicitly zeroed, got %x", cachedUnwrapSlice)
	}

	// 3. Capacity eviction: inserting > maxCached distinct DEKs stays within maxCached and zeroes evicted []byte slices.
	distinctCiphertexts := make([]string, 0, maxCached+3)
	distinctCiphertexts = append(distinctCiphertexts, ctAfterRotate)
	for i := range maxCached + 2 {
		now = now.Add(6 * time.Minute)
		ct, err := enc.Encrypt(t.Context(), fmt.Sprintf("rot-%d", i), aad)
		if err != nil {
			t.Fatal(err)
		}
		distinctCiphertexts = append(distinctCiphertexts, ct)
	}

	evictReaderIface, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Clock:         func() time.Time { return now },
		MaxCachedDEKs: maxCached,
	})
	if err != nil {
		t.Fatal(err)
	}
	evictReader := evictReaderIface.(*cloudKMSEncryptor)

	var trackedSlices [][]byte
	for _, ct := range distinctCiphertexts {
		if _, err := evictReader.Decrypt(t.Context(), ct, aad); err != nil {
			t.Fatalf("evictReader Decrypt: %v", err)
		}
		for _, entry := range evictReader.dekCache.entries {
			alreadyTracked := false
			for _, existing := range trackedSlices {
				if len(existing) > 0 && len(entry.dek) > 0 && &existing[0] == &entry.dek[0] {
					alreadyTracked = true
					break
				}
			}
			if !alreadyTracked {
				trackedSlices = append(trackedSlices, entry.dek)
			}
		}
		if got := len(evictReader.dekCache.entries); got > maxCached {
			t.Fatalf("cache size %d exceeded MaxCachedDEKs %d", got, maxCached)
		}
	}

	zeroedOnEviction := 0
	for _, s := range trackedSlices {
		if allZero(s) {
			zeroedOnEviction++
		}
	}
	if zeroedOnEviction < len(distinctCiphertexts)-maxCached {
		t.Fatalf("expected at least %d evicted DEK slices zeroed, got %d", len(distinctCiphertexts)-maxCached, zeroedOnEviction)
	}

	// 4. Close() explicitly zeroes ALL remaining cached DEKs and active encryption DEKs.
	if err := evictReader.Close(); err != nil {
		t.Fatalf("evictReader.Close: %v", err)
	}
	for i, s := range trackedSlices {
		if !allZero(s) {
			t.Fatalf("tracked unwrap DEK slice %d still contains non-zero key bytes after Close(): %x", i, bytes.TrimRight(s, "\x00"))
		}
	}
	lastActive := enc.activeDEK
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}
	if !allZero(lastActive) || len(enc.dekCache.entries) != 0 {
		t.Fatalf("expected enc.Close() to zero active DEK and clear cache")
	}

	// 5. Legacy kmsaad:v1: direct KMS ciphertexts also reuse a bounded 5m cache and zero cached plaintext on Close().
	legacyReaderIface, err := NewCloudKMSEncryptorWithOptions(keyName, CloudKMSOptions{
		BaseURL:       "https://cloudkms.example/v1",
		HTTPClient:    kms.client(),
		TokenProvider: func(context.Context) (string, error) { return "fixture", nil },
		Clock:         func() time.Time { return now },
		MaxCachedDEKs: maxCached,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyReader := legacyReaderIface.(*cloudKMSEncryptor)
	rawLegacyCt := kms.sealDirect([]byte("legacy-secret-1"), aad)
	legacyEnvelopeCt := kmsAADEnvelope + base64.StdEncoding.EncodeToString(rawLegacyCt)
	beforeLegacyDecrypts := kms.decryptCalls.Load()
	for range 3 {
		opened, err := legacyReader.Open(t.Context(), legacyEnvelopeCt, aad)
		if err != nil || opened.Plaintext != "legacy-secret-1" || !opened.Stale {
			t.Fatalf("legacy Open = (%+v, %v), want Stale legacy-secret-1", opened, err)
		}
	}
	if got := kms.decryptCalls.Load() - beforeLegacyDecrypts; got != 1 {
		t.Fatalf("expected 1 KMS :decrypt call across 3 cached legacy reads, got %d", got)
	}
	var legacyBuf []byte
	for _, entry := range legacyReader.legacyCache.entries {
		legacyBuf = entry.dek
	}
	if len(legacyBuf) == 0 || allZero(legacyBuf) {
		t.Fatal("expected cached legacy plaintext buffer before Close()")
	}
	if err := legacyReader.Close(); err != nil {
		t.Fatal(err)
	}
	if !allZero(legacyBuf) {
		t.Fatal("expected legacyReader.Close() to zero cached legacy plaintext buffer")
	}
}
