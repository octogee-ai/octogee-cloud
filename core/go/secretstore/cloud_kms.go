package secretstore

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

const kmsAADEnvelope = "kmsaad:v1:"

var kmsKeyName = regexp.MustCompile(`^projects/[A-Za-z0-9_:-]+/locations/[a-z0-9-]+/keyRings/[A-Za-z0-9_-]+/cryptoKeys/[A-Za-z0-9_-]+$`)

type cloudKMSEncryptor struct {
	client *GCPSecretManagerStore
	name   string
	cache  *decryptedSecretCache
}

func NewCloudKMSEncryptor(name string) (Encryptor, error) {
	if !kmsKeyName.MatchString(name) {
		return nil, errors.New("invalid Cloud KMS key name")
	}
	return &cloudKMSEncryptor{
		client: NewGCPSecretManagerStore(GCPSecretManagerOptions{BaseURL: "https://cloudkms.googleapis.com/v1"}),
		name:   name,
		cache:  newDecryptedSecretCache(),
	}, nil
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

func (e *cloudKMSEncryptor) Encrypt(ctx context.Context, plaintext, secretContext string) (string, error) {
	if plaintext == "" {
		return "", errors.New("empty plaintext")
	}
	result, err := e.crypt(ctx, "encrypt", "plaintext", "ciphertext", []byte(plaintext), secretContext)
	if err != nil {
		return "", err
	}
	cipher := base64.StdEncoding.EncodeToString(result)
	if secretContext != "" {
		cipher = kmsAADEnvelope + cipher
	}
	return cipher, nil
}

func (e *cloudKMSEncryptor) Open(ctx context.Context, ciphertext, secretContext string) (DecryptedSecret, error) {
	encoded, contextual := strings.CutPrefix(ciphertext, kmsAADEnvelope)
	if contextual && secretContext == "" {
		return DecryptedSecret{}, errors.New("missing encryption context")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return DecryptedSecret{}, errors.New("invalid ciphertext")
	}
	if opened, ok := e.cache.get(ciphertext, secretContext); ok {
		return opened, nil
	}
	aad := ""
	if contextual {
		aad = secretContext
	}
	result, err := e.crypt(ctx, "decrypt", "ciphertext", "plaintext", data, aad)
	if err != nil {
		return DecryptedSecret{}, err
	}
	opened := DecryptedSecret{Plaintext: string(result), Stale: !contextual && secretContext != ""}
	e.cache.put(ciphertext, secretContext, opened)
	return opened, nil
}

func (e *cloudKMSEncryptor) Decrypt(ctx context.Context, ciphertext, secretContext string) (string, error) {
	opened, err := e.Open(ctx, ciphertext, secretContext)
	return opened.Plaintext, err
}
