package secretstore

import (
	"bytes"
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
	"strings"
)

const (
	legacyEnvelope     = "aes256gcm:v1:"
	contextualEnvelope = "aes256gcm:v2:"
	ivBytes            = 12
	tagBytes           = 16
)

type DecryptedSecret struct {
	Plaintext string
	Stale     bool
}

type Encryptor interface {
	Encrypt(ctx context.Context, plaintext string, secretContext string) (string, error)
	Decrypt(ctx context.Context, ciphertext string, secretContext string) (string, error)
	Open(ctx context.Context, ciphertext string, secretContext string) (DecryptedSecret, error)
}

func SecretEncryptionContext(table, uid, secretID string) (string, error) {
	if table == "" || uid == "" || secretID == "" {
		return "", errors.New("secretEncryptionContext requires non-empty table, uid, and secretId")
	}
	return table + ":" + uid + ":" + secretID, nil
}

func parseRootKey(encodedKey, envName string) ([]byte, error) {
	if encodedKey == "" {
		return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", envName)
	}
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != encodedKey {
		return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", envName)
	}
	return key, nil
}

func parsePayload(ciphertext, envelope string) ([]byte, error) {
	encoded := ciphertext[len(envelope):]
	payload, err := base64.StdEncoding.DecodeString(encoded)
	dataOffset := ivBytes + tagBytes
	if err != nil || len(payload) <= dataOffset || base64.StdEncoding.EncodeToString(payload) != encoded {
		return nil, errors.New("invalid encrypted credential")
	}
	return payload, nil
}

func decryptWithKey(key, payload, aad []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCMWithTagSize(block, tagBytes)
	if err != nil {
		return "", err
	}
	dataOffset := ivBytes + tagBytes
	iv := payload[:ivBytes]
	tag := payload[ivBytes:dataOffset]
	ct := payload[dataOffset:]
	sealed := make([]byte, len(ct)+len(tag))
	copy(sealed, ct)
	copy(sealed[len(ct):], tag)
	plaintext, err := gcm.Open(nil, iv, sealed, aad)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

type rootKeyEncryptor struct {
	key         []byte
	previousKey []byte
}

func NewRootKeyEncryptor(encodedKey string, previousEncodedKey ...string) (Encryptor, error) {
	key, err := parseRootKey(encodedKey, "ENCRYPTION_ROOT_KEY")
	if err != nil {
		return nil, err
	}
	var previousKey []byte
	if len(previousEncodedKey) > 0 && previousEncodedKey[0] != "" {
		parsedPrev, err := parseRootKey(previousEncodedKey[0], "ENCRYPTION_ROOT_KEY_PREVIOUS")
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(parsedPrev, key) {
			previousKey = parsedPrev
		}
	}
	return &rootKeyEncryptor{key: key, previousKey: previousKey}, nil
}

func (e *rootKeyEncryptor) Encrypt(_ context.Context, plaintext string, secretContext string) (string, error) {
	if plaintext == "" {
		return "", errors.New("encryptSecret requires non-empty plaintext string")
	}
	envelope := legacyEnvelope
	aadStr := legacyEnvelope
	if secretContext != "" {
		envelope = contextualEnvelope
		aadStr = contextualEnvelope + secretContext
	}
	block, err := aes.NewCipher(e.key)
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
	sealed := gcm.Seal(nil, iv, []byte(plaintext), []byte(aadStr))
	ctLen := len(sealed) - tagBytes
	ct := sealed[:ctLen]
	tag := sealed[ctLen:]
	payload := make([]byte, 0, ivBytes+tagBytes+ctLen)
	payload = append(payload, iv...)
	payload = append(payload, tag...)
	payload = append(payload, ct...)
	return envelope + base64.StdEncoding.EncodeToString(payload), nil
}

func (e *rootKeyEncryptor) Open(_ context.Context, ciphertext string, secretContext string) (DecryptedSecret, error) {
	var payload []byte
	var aad []byte
	var staleOnCurrentKey bool
	var err error

	switch {
	case strings.HasPrefix(ciphertext, contextualEnvelope):
		if secretContext == "" {
			return DecryptedSecret{}, errors.New("decryptSecret requires non-empty context string")
		}
		payload, err = parsePayload(ciphertext, contextualEnvelope)
		if err != nil {
			return DecryptedSecret{}, err
		}
		aad = []byte(contextualEnvelope + secretContext)
		staleOnCurrentKey = false
	case strings.HasPrefix(ciphertext, legacyEnvelope):
		payload, err = parsePayload(ciphertext, legacyEnvelope)
		if err != nil {
			return DecryptedSecret{}, err
		}
		aad = []byte(legacyEnvelope)
		staleOnCurrentKey = secretContext != ""
	default:
		return DecryptedSecret{}, errors.New("unsupported encrypted credential format")
	}

	plaintext, err := decryptWithKey(e.key, payload, aad)
	if err == nil {
		return DecryptedSecret{Plaintext: plaintext, Stale: staleOnCurrentKey}, nil
	}
	if e.previousKey == nil {
		return DecryptedSecret{}, err
	}
	prevPlaintext, prevErr := decryptWithKey(e.previousKey, payload, aad)
	if prevErr != nil {
		return DecryptedSecret{}, err
	}
	return DecryptedSecret{Plaintext: prevPlaintext, Stale: true}, nil
}

func (e *rootKeyEncryptor) Decrypt(ctx context.Context, ciphertext string, secretContext string) (string, error) {
	opened, err := e.Open(ctx, ciphertext, secretContext)
	if err != nil {
		return "", err
	}
	return opened.Plaintext, nil
}

type KeyRing struct {
	targetKeyID string
	keys        map[string]Encryptor
}

func KeyID(encodedKey string) (string, error) {
	raw, err := parseRootKey(encodedKey, "SECRET_STORE_ROOT_KEY")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func NewKeyRing(encodedKey string, previousEncodedKey ...string) (*KeyRing, error) {
	current, err := NewRootKeyEncryptor(encodedKey)
	if err != nil {
		return nil, err
	}
	targetID, err := KeyID(encodedKey)
	if err != nil {
		return nil, err
	}
	keys := map[string]Encryptor{targetID: current}
	if len(previousEncodedKey) > 0 && previousEncodedKey[0] != "" {
		prevEnc, err := NewRootKeyEncryptor(previousEncodedKey[0])
		if err != nil {
			return nil, err
		}
		prevID, err := KeyID(previousEncodedKey[0])
		if err != nil {
			return nil, err
		}
		keys[prevID] = prevEnc
	}
	return &KeyRing{
		targetKeyID: targetID,
		keys:        keys,
	}, nil
}

func (k *KeyRing) TargetKeyID() string {
	return k.targetKeyID
}

func (k *KeyRing) Encryptor(keyID string) (Encryptor, error) {
	enc, ok := k.keys[keyID]
	if !ok {
		return nil, fmt.Errorf("secret store references unavailable key %s", keyID)
	}
	return enc, nil
}
