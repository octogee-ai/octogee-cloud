package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func (d *deploymentReconciler) credentialStore() (secretstore.SecretStore, error) {
	switch d.env["SECRET_STORE_BACKEND"] {
	case "", "postgres":
		ring, err := secretstore.NewKeyRing(valueOr(d.env["SECRET_STORE_ROOT_KEY"], d.env["ENCRYPTION_ROOT_KEY"]), d.env["SECRET_STORE_PREVIOUS_ROOT_KEY"])
		if err != nil {
			return nil, err
		}
		return secretstore.NewPostgresSecretStore(d.store.Pool(), ring, d.store.Schema()), nil
	case "secret-manager":
		return secretstore.NewGCPSecretManagerStore(secretstore.GCPSecretManagerOptions{Getenv: func(k string) string { return d.env[k] }}), nil
	default:
		return nil, errors.New("unsupported credential store")
	}
}
func (d *deploymentReconciler) cleanupCredentials(ctx context.Context, c userCleanup, verify bool) error {
	store, err := d.credentialStore()
	if err != nil {
		return err
	}
	// A legacy cleanup context can also contain product-owned names. Restrict
	// this controller to credentials derived from the validated platform scope.
	for _, name := range platformCredentialNames(c.UID, c.Slug) {
		if verify {
			exists, err := store.SecretExists(ctx, name)
			if err != nil {
				return err
			}
			if exists {
				return errors.New("platform credential remains after erasure")
			}
		} else if _, err := store.DeleteSecret(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

const kmsAADGrantEnvelope = "kmsaad:v1:"

func (g cleanupGoogle) decryptKMSGrant(ctx context.Context, key, encrypted, secretContext string) (string, error) {
	if strings.HasPrefix(encrypted, "kmsdek:") {
		enc, err := secretstore.NewCloudKMSEncryptorWithOptions(key, secretstore.CloudKMSOptions{
			HTTPClient:    g.client,
			TokenProvider: g.tokens.AccessToken,
		})
		if err != nil {
			return "", err
		}
		if closer, ok := enc.(io.Closer); ok {
			defer closer.Close()
		}
		return enc.Decrypt(ctx, encrypted, secretContext)
	}
	encoded, contextual := strings.CutPrefix(encrypted, kmsAADGrantEnvelope)
	if !contextual && strings.HasPrefix(encrypted, "kmsaad:") {
		return "", errors.New("unsupported grant encryption format")
	}
	if contextual && secretContext == "" {
		return "", errors.New("missing grant encryption context")
	}
	rawCipher, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(rawCipher) == 0 {
		return "", errors.New("invalid grant ciphertext")
	}
	reqPayload := map[string][]byte{"ciphertext": rawCipher}
	if contextual {
		reqPayload["additionalAuthenticatedData"] = []byte(secretContext)
	}
	data, err := json.Marshal(reqPayload)
	if err != nil {
		return "", err
	}
	var resp struct {
		Plaintext []byte `json:"plaintext"`
	}
	err = g.request(ctx, "POST", "https://cloudkms.googleapis.com/v1/"+key+":decrypt", bytes.NewReader(data), &resp)
	return string(resp.Plaintext), err
}

func decryptGrant(ctx context.Context, env map[string]string, encrypted string, secretContexts ...string) (string, error) {
	secretContext := ""
	if len(secretContexts) > 0 {
		secretContext = secretContexts[0]
	}
	key := env["OCTOGEE_KMS_KEY_NAME"]
	if key == "" {
		rootKey := valueOr(env["ENCRYPTION_ROOT_KEY"], env["SECRET_STORE_ROOT_KEY"])
		prevKey := valueOr(env["ENCRYPTION_ROOT_KEY_PREVIOUS"], env["SECRET_STORE_PREVIOUS_ROOT_KEY"])
		enc, err := secretstore.NewRootKeyEncryptor(rootKey, prevKey)
		if err != nil {
			return "", err
		}
		val, err := enc.Decrypt(ctx, encrypted, secretContext)
		if err != nil && secretContext != "" && strings.HasPrefix(encrypted, "aes256gcm:v1:") {
			return enc.Decrypt(ctx, encrypted, "")
		}
		return val, err
	}
	g, err := cleanupGoogleClient(env, "cloud-platform")
	if err != nil {
		return "", err
	}
	return g.decryptKMSGrant(ctx, key, encrypted, secretContext)
}

func revokeGoogleGrant(ctx context.Context, client *http.Client, token string) error {
	if token == "" {
		return errors.New("missing connector grant")
	}
	body := url.Values{"token": {token}}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://oauth2.googleapis.com/revoke", strings.NewReader(body.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("provider declined grant revocation")
	}
	return nil
}

func (d *deploymentReconciler) revokeConnector(ctx context.Context, uid string) error {
	grant, err := d.store.Secrets.Get(ctx, uid, "google")
	if err != nil || grant == nil {
		return err
	}
	if grant.Kind != "connector" {
		return errors.New("unexpected connector grant type")
	}
	encrypted := value(grant.EncryptedRefreshToken)
	secretID := "connector:google:refresh_token"
	if encrypted == "" {
		encrypted = value(grant.EncryptedAccessToken)
		secretID = "connector:google:access_token"
	}
	if encrypted == "" {
		return nil
	}
	aad, err := secretstore.SecretEncryptionContext("user_secrets", uid, secretID)
	if err != nil {
		return err
	}
	token, err := decryptGrant(ctx, d.env, encrypted, aad)
	if err != nil {
		return err
	}
	request, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return revokeGoogleGrant(request, cleanupClient(), token)
}

func (d *deploymentReconciler) revokeUserCredentials(ctx context.Context, job platformstate.UserDeletionJob) error {
	c, err := d.externalCleanupScope(ctx, job)
	if err != nil {
		return err
	}
	// Provider revocation is best effort in the existing suspension contract.
	if err := d.revokeConnector(ctx, c.UID); err != nil {
		slog.WarnContext(ctx, "Google connector grant revocation failed during suspension")
	}
	credentialErr := d.cleanupCredentials(ctx, c, false)
	var chatErr error
	if len(c.Agents)+len(c.Projects) > 0 {
		chat, e := d.cleanupChat()
		chatErr = e
		if e == nil {
			bots, doubt, e := d.projectBots(ctx, chat, c)
			for id, name := range doubt {
				slog.ErrorContext(ctx, "closing left a chat account that is not proven to belong to the closed account, and its tokens stay valid", "deletionId", job.DeletionID, "username", name, "chatUserId", id)
			}
			chatErr = errors.Join(e, chat.Erase(ctx, hosts.ChannelEraseSpec{UserIDs: bots}))
		}
	}
	docsErr := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "suspension.delete-project-agent-secrets"}, func(tx *platformstate.Store) error {
		for _, path := range c.AgentPaths {
			if err := tx.Secrets.Delete(ctx, c.UID, strings.TrimPrefix(path, "users/"+c.UID+"/secrets/")); err != nil {
				return err
			}
		}
		return nil
	})
	return errors.Join(credentialErr, chatErr, docsErr)
}
