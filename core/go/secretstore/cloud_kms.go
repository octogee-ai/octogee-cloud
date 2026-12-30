package secretstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	kmsAADEnvelope               = "kmsaad:v1:"
	kmsDEKEnvelopeV2             = "kmsdek:v2:"
	kmsDEKUncontextualEnvelopeV2 = "kmsdek:v2u:"
	kmsDEKWrapAADPrefix          = "octogee-kms-dek:v2:"
	kmsDEKBytes                  = 32
)

var kmsKeyName = regexp.MustCompile(`^projects/[A-Za-z0-9_:-]+/locations/[a-z0-9-]+/keyRings/[A-Za-z0-9_-]+/cryptoKeys/[A-Za-z0-9_-]+$`)

// CanonicalEncryptionAAD formats a collision-free, length-prefixed v2 AAD
// binding (tenantID, scope, resourceID) so delimiter characters inside any
// component can never collide across tenant/scope/resource boundaries.
func CanonicalEncryptionAAD(tenantID, scope, resourceID string) (string, error) {
	if tenantID == "" || scope == "" || resourceID == "" {
		return "", errors.New("CanonicalEncryptionAAD requires non-empty tenantID, scope, and resourceID")
	}
	return fmt.Sprintf("v2:%d:%s|%d:%s|%d:%s", len(tenantID), tenantID, len(scope), scope, len(resourceID), resourceID), nil
}

type CloudKMSOptions struct {
	BaseURL       string
	HTTPClient    *http.Client
	TokenProvider TokenProvider
	Fallback      Encryptor
	Clock         func() time.Time
	DEKTTL        time.Duration
	MaxCachedDEKs int
}

type cloudKMSEncryptor struct {
	client      *GCPSecretManagerStore
	name        string
	fallback    Encryptor
	now         func() time.Time
	dekTTL      time.Duration
	dekCache    *dekCache
	legacyCache *dekCache

	activeMu        sync.Mutex
	activeDEK       []byte
	activeWrapped   string
	activeExpiresAt time.Time
}

func NewCloudKMSEncryptor(name string) (Encryptor, error) {
	return NewCloudKMSEncryptorWithOptions(name, CloudKMSOptions{})
}

func NewCloudKMSEncryptorWithOptions(name string, opts CloudKMSOptions) (Encryptor, error) {
	if !kmsKeyName.MatchString(name) {
		return nil, errors.New("invalid Cloud KMS key name")
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://cloudkms.googleapis.com/v1"
	}
	now := opts.Clock
	if now == nil {
		now = time.Now
	}
	dekTTL := opts.DEKTTL
	if dekTTL <= 0 {
		dekTTL = defaultDEKTTL
	}
	return &cloudKMSEncryptor{
		client: NewGCPSecretManagerStore(GCPSecretManagerOptions{
			BaseURL:       baseURL,
			HTTPClient:    opts.HTTPClient,
			TokenProvider: opts.TokenProvider,
			Now:           now,
		}),
		name:        name,
		fallback:    opts.Fallback,
		now:         now,
		dekTTL:      dekTTL,
		dekCache:    newDEKCache(now, dekTTL, opts.MaxCachedDEKs),
		legacyCache: newDEKCache(now, dekTTL, opts.MaxCachedDEKs),
	}, nil
}

func (e *cloudKMSEncryptor) Close() error {
	e.activeMu.Lock()
	if len(e.activeDEK) > 0 {
		clear(e.activeDEK)
	}
	e.activeDEK = nil
	e.activeWrapped = ""
	e.activeExpiresAt = time.Time{}
	e.activeMu.Unlock()

	e.dekCache.close()
	e.legacyCache.close()
	return nil
}

func (e *cloudKMSEncryptor) crypt(ctx context.Context, method, input, output string, data []byte, aad string) ([]byte, error) {
	request := map[string][]byte{input: data}
	if aad != "" {
		request["additionalAuthenticatedData"] = []byte(aad)
	}
	var response map[string]any
	if err := e.client.doJSON(ctx, http.MethodPost, e.name+":"+method, request, &response); err != nil {
		return nil, errors.New("Cloud KMS " + method + " failed")
	}
	encoded, _ := response[output].(string)
	result, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(result) == 0 {
		return nil, errors.New("Cloud KMS returned invalid " + output)
	}
	return result, nil
}

func (e *cloudKMSEncryptor) wrapAAD() string {
	return kmsDEKWrapAADPrefix + e.name
}

func (e *cloudKMSEncryptor) envelopeGCMAAD(envelopePrefix, wrappedB64, secretContext string) []byte {
	return []byte(fmt.Sprintf(
		"%s%d:%s|%d:%s|%d:%s",
		envelopePrefix,
		len(e.name), e.name,
		len(wrappedB64), wrappedB64,
		len(secretContext), secretContext,
	))
}

func (e *cloudKMSEncryptor) currentOrRotateActiveDEK(ctx context.Context) ([]byte, string, error) {
	e.activeMu.Lock()
	defer e.activeMu.Unlock()

	now := e.now()
	if len(e.activeDEK) == kmsDEKBytes && e.activeWrapped != "" && now.Before(e.activeExpiresAt) {
		dekCopy := make([]byte, kmsDEKBytes)
		copy(dekCopy, e.activeDEK)
		return dekCopy, e.activeWrapped, nil
	}
	if len(e.activeDEK) > 0 {
		clear(e.activeDEK)
		e.activeDEK = nil
		e.activeWrapped = ""
		e.activeExpiresAt = time.Time{}
	}

	freshDEK := make([]byte, kmsDEKBytes)
	if _, err := io.ReadFull(rand.Reader, freshDEK); err != nil {
		clear(freshDEK)
		return nil, "", err
	}
	wrappedRaw, err := e.crypt(ctx, "encrypt", "plaintext", "ciphertext", freshDEK, e.wrapAAD())
	if err != nil {
		clear(freshDEK)
		return nil, "", err
	}
	wrappedB64 := base64.StdEncoding.EncodeToString(wrappedRaw)
	e.activeDEK = freshDEK
	e.activeWrapped = wrappedB64
	e.activeExpiresAt = now.Add(e.dekTTL)
	e.dekCache.put(wrappedB64, freshDEK)

	dekCopy := make([]byte, kmsDEKBytes)
	copy(dekCopy, freshDEK)
	return dekCopy, wrappedB64, nil
}

func (e *cloudKMSEncryptor) unwrapDEK(ctx context.Context, wrappedB64 string) ([]byte, error) {
	if cached, ok := e.dekCache.get(wrappedB64); ok {
		return cached, nil
	}
	wrappedRaw, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil || len(wrappedRaw) == 0 || base64.StdEncoding.EncodeToString(wrappedRaw) != wrappedB64 {
		return nil, errors.New("invalid wrapped DEK")
	}
	dek, err := e.crypt(ctx, "decrypt", "ciphertext", "plaintext", wrappedRaw, e.wrapAAD())
	if err != nil {
		return nil, err
	}
	if len(dek) != kmsDEKBytes {
		clear(dek)
		return nil, errors.New("Cloud KMS returned invalid DEK length")
	}
	e.dekCache.put(wrappedB64, dek)
	return dek, nil
}

func parseEnvelopeParts(ciphertext, prefix string) (string, []byte, error) {
	rest := ciphertext[len(prefix):]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 || strings.IndexByte(rest[dot+1:], '.') != -1 {
		return "", nil, errors.New("invalid KMS envelope ciphertext")
	}
	wrappedB64 := rest[:dot]
	payloadB64 := rest[dot+1:]
	payload, err := base64.StdEncoding.DecodeString(payloadB64)
	dataOffset := ivBytes + tagBytes
	if err != nil || len(payload) <= dataOffset || base64.StdEncoding.EncodeToString(payload) != payloadB64 {
		return "", nil, errors.New("invalid KMS envelope payload")
	}
	return wrappedB64, payload, nil
}

func (e *cloudKMSEncryptor) Encrypt(ctx context.Context, plaintext, secretContext string) (string, error) {
	if plaintext == "" {
		return "", errors.New("empty plaintext")
	}
	dek, wrappedB64, err := e.currentOrRotateActiveDEK(ctx)
	if err != nil {
		return "", err
	}
	defer clear(dek)

	prefix := kmsDEKUncontextualEnvelopeV2
	if secretContext != "" {
		prefix = kmsDEKEnvelopeV2
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCMWithTagSize(block, tagBytes)
	if err != nil {
		return "", err
	}
	iv := make([]byte, ivBytes)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	aad := e.envelopeGCMAAD(prefix, wrappedB64, secretContext)
	sealed := gcm.Seal(nil, iv, []byte(plaintext), aad)
	ctLen := len(sealed) - tagBytes
	ct := sealed[:ctLen]
	tag := sealed[ctLen:]
	payload := make([]byte, 0, ivBytes+tagBytes+ctLen)
	payload = append(payload, iv...)
	payload = append(payload, tag...)
	payload = append(payload, ct...)
	return prefix + wrappedB64 + "." + base64.StdEncoding.EncodeToString(payload), nil
}

func (e *cloudKMSEncryptor) Open(ctx context.Context, ciphertext, secretContext string) (DecryptedSecret, error) {
	switch {
	case strings.HasPrefix(ciphertext, kmsDEKEnvelopeV2):
		if secretContext == "" {
			return DecryptedSecret{}, errors.New("missing encryption context")
		}
		wrappedB64, payload, err := parseEnvelopeParts(ciphertext, kmsDEKEnvelopeV2)
		if err != nil {
			return DecryptedSecret{}, err
		}
		dek, err := e.unwrapDEK(ctx, wrappedB64)
		if err != nil {
			return DecryptedSecret{}, err
		}
		defer clear(dek)
		plaintext, err := decryptWithKey(dek, payload, e.envelopeGCMAAD(kmsDEKEnvelopeV2, wrappedB64, secretContext))
		if err != nil {
			return DecryptedSecret{}, err
		}
		return DecryptedSecret{Plaintext: plaintext, Stale: false}, nil

	case strings.HasPrefix(ciphertext, kmsDEKUncontextualEnvelopeV2):
		wrappedB64, payload, err := parseEnvelopeParts(ciphertext, kmsDEKUncontextualEnvelopeV2)
		if err != nil {
			return DecryptedSecret{}, err
		}
		dek, err := e.unwrapDEK(ctx, wrappedB64)
		if err != nil {
			return DecryptedSecret{}, err
		}
		defer clear(dek)
		plaintext, err := decryptWithKey(dek, payload, e.envelopeGCMAAD(kmsDEKUncontextualEnvelopeV2, wrappedB64, ""))
		if err != nil {
			return DecryptedSecret{}, err
		}
		return DecryptedSecret{Plaintext: plaintext, Stale: secretContext != ""}, nil

	case strings.HasPrefix(ciphertext, contextualEnvelope), strings.HasPrefix(ciphertext, legacyEnvelope):
		if e.fallback == nil {
			return DecryptedSecret{}, errors.New("fallback root-key encryptor is not configured")
		}
		opened, err := e.fallback.Open(ctx, ciphertext, secretContext)
		if err != nil {
			return DecryptedSecret{}, err
		}
		return DecryptedSecret{Plaintext: opened.Plaintext, Stale: true}, nil

	case strings.HasPrefix(ciphertext, "kmsdek:"):
		return DecryptedSecret{}, errors.New("unsupported KMS envelope version")
	}

	// Legacy v1 (kmsaad:v1:) and v0 (raw base64 direct KMS ciphertext) support during rotation.
	encoded, contextual := strings.CutPrefix(ciphertext, kmsAADEnvelope)
	if !contextual && strings.HasPrefix(ciphertext, "kmsaad:") {
		return DecryptedSecret{}, errors.New("unsupported KMS AAD version")
	}
	if contextual && secretContext == "" {
		return DecryptedSecret{}, errors.New("missing encryption context")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 || base64.StdEncoding.EncodeToString(data) != encoded {
		return DecryptedSecret{}, errors.New("invalid ciphertext")
	}
	aad := ""
	if contextual {
		aad = secretContext
	}
	legacyKeySum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s|%s", len(aad), aad, ciphertext)))
	legacyKey := hex.EncodeToString(legacyKeySum[:])
	if cached, ok := e.legacyCache.get(legacyKey); ok {
		defer clear(cached)
		return DecryptedSecret{Plaintext: string(cached), Stale: true}, nil
	}
	result, err := e.crypt(ctx, "decrypt", "ciphertext", "plaintext", data, aad)
	if err != nil {
		return DecryptedSecret{}, err
	}
	e.legacyCache.put(legacyKey, result)
	defer clear(result)
	return DecryptedSecret{Plaintext: string(result), Stale: true}, nil
}

func (e *cloudKMSEncryptor) Decrypt(ctx context.Context, ciphertext, secretContext string) (string, error) {
	opened, err := e.Open(ctx, ciphertext, secretContext)
	return opened.Plaintext, err
}
