package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"golang.org/x/sync/singleflight"
)

var tokenURLs = map[string]string{
	"google":    "https://oauth2.googleapis.com/token",
	"microsoft": "https://login.microsoftonline.com/common/oauth2/v2.0/token",
	"github":    "https://github.com/login/oauth/access_token",
}

func Implemented(id string) bool {
	switch id {
	case "github", "google", "microsoft", "vercel", "cloudflare", "gemini", "netlify", "npm", "docker", "aws", "gcp", "azure", "obsidian":
		return true
	}
	return false
}

type TokenStore interface {
	Get(context.Context, string, string) (*platformstate.UserSecret, error)
	UpdateConnectorTokens(context.Context, string, platformstate.UserSecret, string, string, map[string]any) error
}

type Reader struct {
	Store     TokenStore
	Encryptor secretstore.Encryptor
	Client    *http.Client
	Now       func() time.Time
	Getenv    func(string) string
	inflight  singleflight.Group
}

func (r *Reader) now() int64 {
	if r.Now != nil {
		return r.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (r *Reader) configured(key string) string {
	getenv := r.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	value := strings.TrimSpace(getenv(key))
	if value == "placeholder" {
		return ""
	}
	return value
}

func fresh(s *platformstate.UserSecret, now int64) bool {
	tokens, _ := s.Detail["tokens"].(map[string]any)
	var expires int64
	switch v := tokens["expiresAt"].(type) {
	case float64:
		expires = int64(v)
	case int64:
		expires = v
	case int:
		expires = int64(v)
	case json.Number:
		expires, _ = v.Int64()
	default:
		return true
	}
	return expires > now+60000
}

func valid(s *platformstate.UserSecret) bool {
	return s != nil && s.Kind == "connector" && s.EncryptedAccessToken != nil && strings.TrimSpace(*s.EncryptedAccessToken) != ""
}

const ConnectorTokenAADWriteEnv = "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE"

func ConnectorTokenAADWriteEnabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(ConnectorTokenAADWriteEnv))
	if raw == "" {
		return true
	}
	return !strings.EqualFold(raw, "false")
}

func ConnectorAccessTokenAAD(uid, connectorID string) (string, error) {
	return secretstore.SecretEncryptionContext("user_secrets", uid, "connector:"+connectorID+":access_token")
}

func ConnectorRefreshTokenAAD(uid, connectorID string) (string, error) {
	return secretstore.SecretEncryptionContext("user_secrets", uid, "connector:"+connectorID+":refresh_token")
}

func ConnectorFieldAAD(uid, connectorID, fieldKey string) (string, error) {
	return secretstore.SecretEncryptionContext("user_secrets", uid, "connector:"+connectorID+":field:"+fieldKey)
}

func DecryptConnectorSecret(ctx context.Context, enc secretstore.Encryptor, ciphertext, secretContext string) (string, error) {
	val, err := enc.Decrypt(ctx, ciphertext, secretContext)
	if err != nil && secretContext != "" && strings.HasPrefix(ciphertext, "aes256gcm:v1:") {
		return enc.Decrypt(ctx, ciphertext, "")
	}
	return val, err
}

type tokenResult struct{ value, reason string }

func (r *Reader) ReadFreshToken(ctx context.Context, uid, id string) (string, string, error) {
	if !Implemented(id) {
		return "", "unknown_connector", nil
	}
	key := uid + "\x00" + id
	result := r.inflight.DoChan(key, func() (any, error) {
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
		defer cancel()
		value, reason, err := r.read(bounded, uid, id)
		return tokenResult{value, reason}, err
	})
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case res := <-result:
		if res.Err != nil {
			return "", "", res.Err
		}
		out := res.Val.(tokenResult)
		return out.value, out.reason, nil
	}
}

func (r *Reader) ReadAccessToken(ctx context.Context, uid, id string) (string, error) {
	value, _, err := r.ReadFreshToken(ctx, uid, id)
	return value, err
}

func (r *Reader) read(ctx context.Context, uid, id string) (string, string, error) {
	secret, err := r.Store.Get(ctx, uid, id)
	if err != nil {
		return "", "", err
	}
	if !valid(secret) {
		return "", "not_connected", nil
	}
	if r.Encryptor == nil {
		return "", "", errors.New("credential encryption unavailable")
	}
	accessAAD, err := ConnectorAccessTokenAAD(uid, id)
	if err != nil {
		return "", "", err
	}
	if fresh(secret, r.now()) {
		value, err := DecryptConnectorSecret(ctx, r.Encryptor, *secret.EncryptedAccessToken, accessAAD)
		return value, "", err
	}
	endpoint := tokenURLs[id]
	if endpoint == "" || secret.EncryptedRefreshToken == nil || *secret.EncryptedRefreshToken == "" {
		return "", "reauth_required", nil
	}
	prefix := strings.ToUpper(id)
	clientID, clientSecret := r.configured(prefix+"_CLIENT_ID"), r.configured(prefix+"_CLIENT_SECRET")
	if clientID == "" || clientSecret == "" {
		return "", "reauth_required", nil
	}
	refreshAAD, err := ConnectorRefreshTokenAAD(uid, id)
	if err != nil {
		return "", "", err
	}
	refresh, err := DecryptConnectorSecret(ctx, r.Encryptor, *secret.EncryptedRefreshToken, refreshAAD)
	if err != nil {
		return "", "", err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}, "client_secret": {clientSecret}}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
		Type    string `json:"token_type"`
		Error   string `json:"error"`
	}
	if resp.StatusCode/100 != 2 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || out.Error != "" || out.Access == "" {
		return r.reread(ctx, uid, id, *secret.EncryptedAccessToken)
	}
	writeAccessAAD := ""
	writeRefreshAAD := ""
	if ConnectorTokenAADWriteEnabled(r.Getenv) {
		writeAccessAAD = accessAAD
		writeRefreshAAD = refreshAAD
	}
	access, err := r.Encryptor.Encrypt(ctx, out.Access, writeAccessAAD)
	if err != nil {
		return "", "", err
	}
	rotated := *secret.EncryptedRefreshToken
	if out.Refresh != "" {
		rotated, err = r.Encryptor.Encrypt(ctx, out.Refresh, writeRefreshAAD)
		if err != nil {
			return "", "", err
		}
	}
	now := r.now()
	tokens := map[string]any{}
	previous, _ := secret.Detail["tokens"].(map[string]any)
	maps.Copy(tokens, previous)
	if out.Type == "" {
		out.Type, _ = tokens["tokenType"].(string)
		if out.Type == "" {
			out.Type = "bearer"
		}
	}
	tokens["tokenType"], tokens["expiresAt"] = out.Type, nil
	if out.Expires > 0 {
		tokens["expiresAt"] = now + out.Expires*1000
	}
	detail := map[string]any{}
	maps.Copy(detail, secret.Detail)
	detail["tokens"], detail["updatedAt"] = tokens, now
	err = r.Store.UpdateConnectorTokens(ctx, uid, *secret, access, rotated, detail)
	var missing *platformstate.MissingRecordError
	var mismatch *platformstate.FenceMismatchError
	if errors.As(err, &missing) || errors.As(err, &mismatch) {
		return r.reread(ctx, uid, id, *secret.EncryptedAccessToken)
	}
	if err != nil {
		return "", "", err
	}
	return out.Access, "", nil
}

func (r *Reader) reread(ctx context.Context, uid, id, old string) (string, string, error) {
	latest, err := r.Store.Get(ctx, uid, id)
	if err != nil {
		return "", "", err
	}
	if !valid(latest) {
		return "", "not_connected", nil
	}
	if *latest.EncryptedAccessToken == old || !fresh(latest, r.now()) {
		return "", "reauth_required", nil
	}
	accessAAD, err := ConnectorAccessTokenAAD(uid, id)
	if err != nil {
		return "", "", err
	}
	value, err := DecryptConnectorSecret(ctx, r.Encryptor, *latest.EncryptedAccessToken, accessAAD)
	return value, "", err
}

func (r *Reader) RevokeForDeletion(ctx context.Context, uid string) error {
	grant, err := r.Store.Get(ctx, uid, "google")
	if err != nil || grant == nil {
		return err
	}
	if grant.Kind != "connector" || r.Encryptor == nil {
		return errors.New("connector revocation unavailable")
	}
	ciphertext := grant.EncryptedRefreshToken
	aadFn := ConnectorRefreshTokenAAD
	if ciphertext == nil || *ciphertext == "" {
		ciphertext = grant.EncryptedAccessToken
		aadFn = ConnectorAccessTokenAAD
	}
	if ciphertext == nil || *ciphertext == "" {
		return nil
	}
	aad, err := aadFn(uid, "google")
	if err != nil {
		return err
	}
	token, err := DecryptConnectorSecret(ctx, r.Encryptor, *ciphertext, aad)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/revoke", strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New("connector provider revocation failed")
	}
	return nil
}
