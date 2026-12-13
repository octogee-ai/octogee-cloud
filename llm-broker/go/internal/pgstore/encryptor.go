package pgstore

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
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

type Encryptor struct {
	key         []byte
	previousKey []byte
}

func parseRootKey(encoded string, envName string) ([]byte, error) {
	if encoded == "" {
		return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", envName)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 32 || base64.StdEncoding.EncodeToString(raw) != encoded {
		return nil, fmt.Errorf("%s must be a base64-encoded 32-byte key", envName)
	}
	return raw, nil
}

func NewRootKeyEncryptor(encodedKey string, previousEncodedKey string) (*Encryptor, error) {
	key, err := parseRootKey(encodedKey, "ENCRYPTION_ROOT_KEY")
	if err != nil {
		return nil, err
	}
	var prev []byte
	if previousEncodedKey != "" {
		parsedPrev, err := parseRootKey(previousEncodedKey, "ENCRYPTION_ROOT_KEY_PREVIOUS")
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(parsedPrev, key) {
			prev = parsedPrev
		}
	}
	return &Encryptor{key: key, previousKey: prev}, nil
}

func parseCipherPayload(ciphertext string, envelope string) ([]byte, error) {
	encoded := ciphertext[len(envelope):]
	payload, err := base64.StdEncoding.DecodeString(encoded)
	dataOffset := ivBytes + tagBytes
	if err != nil || len(payload) <= dataOffset || base64.StdEncoding.EncodeToString(payload) != encoded {
		return nil, errors.New("invalid encrypted credential")
	}
	return payload, nil
}

func decryptWithKey(key []byte, payload []byte, aad []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	dataOffset := ivBytes + tagBytes
	iv := payload[:ivBytes]
	tag := payload[ivBytes:dataOffset]
	sealed := payload[dataOffset:]
	combined := make([]byte, len(sealed)+len(tag))
	copy(combined, sealed)
	copy(combined[len(sealed):], tag)
	plain, err := gcm.Open(nil, iv, combined, aad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (e *Encryptor) Open(ciphertext string, context ...string) (DecryptedSecret, error) {
	hasContext := len(context) > 0
	var ctxVal string
	if hasContext {
		ctxVal = context[0]
		if ctxVal == "" {
			return DecryptedSecret{}, errors.New("decryptSecret requires non-empty context string")
		}
	}

	var payload []byte
	var aad []byte
	var staleOnCurrent bool
	var err error

	switch {
	case strings.HasPrefix(ciphertext, contextualEnvelope):
		if !hasContext {
			return DecryptedSecret{}, errors.New("decryptSecret requires non-empty context string")
		}
		payload, err = parseCipherPayload(ciphertext, contextualEnvelope)
		if err != nil {
			return DecryptedSecret{}, err
		}
		aad = []byte(contextualEnvelope + ctxVal)
		staleOnCurrent = false
	case strings.HasPrefix(ciphertext, legacyEnvelope):
		payload, err = parseCipherPayload(ciphertext, legacyEnvelope)
		if err != nil {
			return DecryptedSecret{}, err
		}
		aad = []byte(legacyEnvelope)
		staleOnCurrent = hasContext
	default:
		return DecryptedSecret{}, errors.New("unsupported encrypted credential format")
	}

	plain, err := decryptWithKey(e.key, payload, aad)
	if err == nil {
		return DecryptedSecret{Plaintext: plain, Stale: staleOnCurrent}, nil
	}
	if len(e.previousKey) == 0 {
		return DecryptedSecret{}, err
	}
	plainPrev, prevErr := decryptWithKey(e.previousKey, payload, aad)
	if prevErr == nil {
		return DecryptedSecret{Plaintext: plainPrev, Stale: true}, nil
	}
	return DecryptedSecret{}, err
}

func (e *Encryptor) Decrypt(ciphertext string, context ...string) (string, error) {
	opened, err := e.Open(ciphertext, context...)
	if err != nil {
		return "", err
	}
	return opened.Plaintext, nil
}

func (e *Encryptor) Encrypt(plaintext string, context ...string) (string, error) {
	if plaintext == "" {
		return "", errors.New("encryptSecret requires non-empty plaintext string")
	}
	hasContext := len(context) > 0
	envelope := legacyEnvelope
	aad := []byte(legacyEnvelope)
	if hasContext {
		if context[0] == "" {
			return "", errors.New("encryptSecret requires non-empty context string")
		}
		envelope = contextualEnvelope
		aad = []byte(contextualEnvelope + context[0])
	}
	block, err := aes.NewCipher(e.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, ivBytes)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return "", err
	}
	sealedWithTag := gcm.Seal(nil, iv, []byte(plaintext), aad)
	tagStart := len(sealedWithTag) - tagBytes
	sealed := sealedWithTag[:tagStart]
	tag := sealedWithTag[tagStart:]
	payload := make([]byte, 0, ivBytes+tagBytes+len(sealed))
	payload = append(payload, iv...)
	payload = append(payload, tag...)
	payload = append(payload, sealed...)
	return envelope + base64.StdEncoding.EncodeToString(payload), nil
}
