package pgstore

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	secretNameRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
	secretVersionRe = regexp.MustCompile(`^[1-9]\d{0,9}$`)
)

type SecretNotFoundError struct {
	Message string
}

func (e *SecretNotFoundError) Error() string {
	return e.Message
}

func IsSecretNotFound(err error) bool {
	var target *SecretNotFoundError
	return errors.As(err, &target)
}

type SecretReader interface {
	ReadSecret(ctx context.Context, name string, version string) (string, error)
}

type SecretStoreKeyRing struct {
	TargetKeyID string
	encryptors  map[string]*Encryptor
}

func keyIDForEncoded(encodedKey string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func NewSecretStoreKeyRing(encodedKey string, previousKey string) (*SecretStoreKeyRing, error) {
	current, err := NewRootKeyEncryptor(encodedKey, "")
	if err != nil {
		return nil, err
	}
	targetID, err := keyIDForEncoded(encodedKey)
	if err != nil {
		return nil, err
	}
	encryptors := map[string]*Encryptor{targetID: current}
	if previousKey != "" {
		prevEnc, err := NewRootKeyEncryptor(previousKey, "")
		if err != nil {
			return nil, err
		}
		prevID, err := keyIDForEncoded(previousKey)
		if err != nil {
			return nil, err
		}
		encryptors[prevID] = prevEnc
	}
	return &SecretStoreKeyRing{
		TargetKeyID: targetID,
		encryptors:  encryptors,
	}, nil
}

func (r *SecretStoreKeyRing) Encryptor(id string) (*Encryptor, error) {
	enc, ok := r.encryptors[id]
	if !ok {
		return nil, fmt.Errorf("secret store references unavailable key %s", id)
	}
	return enc, nil
}

func validateSecretName(name string) (string, error) {
	if !secretNameRe.MatchString(name) {
		return "", errors.New("invalid secret name")
	}
	return name, nil
}

func parseSecretVersion(version string) (*int32, error) {
	if version == "" || version == "latest" {
		return nil, nil
	}
	if !secretVersionRe.MatchString(version) {
		return nil, errors.New("invalid secret version")
	}
	n, err := strconv.ParseInt(version, 10, 64)
	if err != nil || n > 2147483647 {
		return nil, errors.New("invalid secret version")
	}
	v := int32(n)
	return &v, nil
}

type PostgresSecretStore struct {
	pool   DBQuerier
	keys   *SecretStoreKeyRing
	schema string
}

func NewPostgresSecretStore(pool DBQuerier, keys *SecretStoreKeyRing, schema string) *PostgresSecretStore {
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	return &PostgresSecretStore{
		pool:   pool,
		keys:   keys,
		schema: schema,
	}
}

func (s *PostgresSecretStore) ReadSecret(ctx context.Context, name string, version string) (string, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return "", err
	}
	if version == "" {
		version = "latest"
	}
	verNum, err := parseSecretVersion(version)
	if err != nil {
		return "", err
	}
	ident := pgx.Identifier{s.schema}.Sanitize()
	query := fmt.Sprintf(
		`SELECT v.name, v.version, v.key_id, v.ciphertext, v.enabled
		   FROM %s.runtime_secrets s
		   JOIN %s.runtime_secret_versions v
		     ON v.name = s.name
		    AND v.version = COALESCE($2::integer, s.last_version)
		  WHERE s.name = $1`,
		ident, ident,
	)
	var rowName string
	var rowVersion int32
	var keyID, ciphertext string
	var enabled bool
	err = s.pool.QueryRow(ctx, query, validName, verNum).Scan(&rowName, &rowVersion, &keyID, &ciphertext, &enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &SecretNotFoundError{Message: fmt.Sprintf("secret %s version %s does not exist", validName, version)}
	}
	if err != nil {
		return "", err
	}
	if !enabled {
		return "", fmt.Errorf("secret %s version %s is disabled", validName, version)
	}
	enc, err := s.keys.Encryptor(keyID)
	if err != nil {
		return "", err
	}
	secCtx := fmt.Sprintf("runtime_secrets:%s:%d", rowName, rowVersion)
	plain, err := enc.Decrypt(ciphertext, secCtx)
	if err != nil {
		return "", err
	}
	var payload struct {
		Name    *string `json:"name"`
		Version *int32  `json:"version"`
		Value   *string `json:"value"`
	}
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return "", err
	}
	if payload.Name == nil || *payload.Name != rowName || payload.Version == nil || *payload.Version != rowVersion || payload.Value == nil {
		return "", errors.New("secret ciphertext does not match its row")
	}
	return *payload.Value, nil
}

type GCPTokenSource struct {
	mu          sync.Mutex
	httpClient  *http.Client
	getenv      func(string) string
	now         func() time.Time
	metadataURL string
	tokenURL    string
	cachedToken string
	expiresAt   time.Time
}

func NewGCPTokenSource(httpClient *http.Client, getenv func(string) string) *GCPTokenSource {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return &GCPTokenSource{
		httpClient:  httpClient,
		getenv:      getenv,
		now:         time.Now,
		metadataURL: "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token",
		tokenURL:    "https://oauth2.googleapis.com/token",
	}
}

func (g *GCPTokenSource) SetEndpoints(metadataURL, tokenURL string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if metadataURL != "" {
		g.metadataURL = metadataURL
	}
	if tokenURL != "" {
		g.tokenURL = tokenURL
	}
}

func (g *GCPTokenSource) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	if g.cachedToken != "" && g.now().Add(60*time.Second).Before(g.expiresAt) {
		tok := g.cachedToken
		g.mu.Unlock()
		return tok, nil
	}
	credsPath := strings.TrimSpace(g.getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	metadataURL := g.metadataURL
	defaultTokenURL := g.tokenURL
	g.mu.Unlock()

	var tok string
	var ttl time.Duration
	var err error
	if credsPath != "" {
		tok, ttl, err = g.fetchServiceAccountToken(ctx, credsPath, defaultTokenURL)
	} else {
		tok, ttl, err = g.fetchMetadataToken(ctx, metadataURL)
	}
	if err != nil {
		return "", err
	}

	g.mu.Lock()
	g.cachedToken = tok
	g.expiresAt = g.now().Add(ttl)
	g.mu.Unlock()
	return tok, nil
}

func (g *GCPTokenSource) fetchMetadataToken(ctx context.Context, metadataURL string) (string, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("GCE metadata token failed with status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", 0, errors.New("invalid GCE metadata token response")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return parsed.AccessToken, ttl, nil
}

func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("invalid service account private key PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("service account private key is not RSA")
		}
		return rsaKey, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func (g *GCPTokenSource) fetchServiceAccountToken(ctx context.Context, credsPath string, defaultTokenURL string) (string, time.Duration, error) {
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		return "", 0, err
	}
	var sa struct {
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &sa); err != nil {
		return "", 0, err
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return "", 0, errors.New("GOOGLE_APPLICATION_CREDENTIALS missing client_email or private_key")
	}
	privKey, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return "", 0, err
	}
	tokenURI := sa.TokenURI
	if tokenURI == "" || strings.HasPrefix(defaultTokenURL, "http://") {
		tokenURI = defaultTokenURL
	}
	now := g.now().Unix()
	headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsJSON, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": "https://www.googleapis.com/auth/cloud-platform",
		"aud":   tokenURI,
		"iat":   now,
		"exp":   now + 3600,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", 0, err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("OAuth token exchange failed with status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.AccessToken == "" {
		return "", 0, errors.New("invalid OAuth token response")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 50 * time.Minute
	}
	return parsed.AccessToken, ttl, nil
}

type SecretManagerStore struct {
	projectID   string
	baseURL     string
	httpClient  *http.Client
	tokenSource *GCPTokenSource
}

func NewSecretManagerStore(projectID string, baseURL string, httpClient *http.Client, tokenSource *GCPTokenSource) *SecretManagerStore {
	if baseURL == "" {
		baseURL = "https://secretmanager.googleapis.com"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	if tokenSource == nil {
		tokenSource = NewGCPTokenSource(httpClient, os.Getenv)
	}
	return &SecretManagerStore{
		projectID:   projectID,
		baseURL:     baseURL,
		httpClient:  httpClient,
		tokenSource: tokenSource,
	}
}

func (s *SecretManagerStore) ReadSecret(ctx context.Context, name string, version string) (string, error) {
	if s.projectID == "" {
		return "", errors.New("GCP_PROJECT_ID (or GOOGLE_CLOUD_PROJECT) must be set for Secret Manager access")
	}
	if version == "" {
		version = "latest"
	}
	token, err := s.tokenSource.Token(ctx)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/%s:access",
		s.baseURL,
		url.PathEscape(s.projectID),
		url.PathEscape(name),
		url.PathEscape(version),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", &SecretNotFoundError{Message: fmt.Sprintf("secret %s version %s does not exist", name, version)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Secret Manager access failed with status %d", resp.StatusCode)
	}
	var parsed struct {
		Payload *struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if parsed.Payload == nil || parsed.Payload.Data == "" {
		return "", fmt.Errorf("Secret %s has no payload", name)
	}
	decoded, err := base64.StdEncoding.DecodeString(parsed.Payload.Data)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(parsed.Payload.Data)
		if err != nil {
			return "", err
		}
	}
	return string(decoded), nil
}

type LazyRuntimeSecretReader struct {
	mu      sync.Mutex
	getenv  func(string) string
	poolFn  func(context.Context) (DBQuerier, error)
	httpCli *http.Client
	schema  string
	inner   SecretReader
}

func NewLazyRuntimeSecretReader(getenv func(string) string, poolFn func(context.Context) (DBQuerier, error), httpCli *http.Client, schema string) *LazyRuntimeSecretReader {
	if getenv == nil {
		getenv = os.Getenv
	}
	if schema == "" {
		schema = DefaultPlatformStateSchema
	}
	return &LazyRuntimeSecretReader{
		getenv:  getenv,
		poolFn:  poolFn,
		httpCli: httpCli,
		schema:  schema,
	}
}

func (r *LazyRuntimeSecretReader) ReadSecret(ctx context.Context, name string, version string) (string, error) {
	reader, err := r.getOrInit(ctx)
	if err != nil {
		return "", err
	}
	return reader.ReadSecret(ctx, name, version)
}

func (r *LazyRuntimeSecretReader) getOrInit(ctx context.Context) (SecretReader, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inner != nil {
		return r.inner, nil
	}
	backend := r.getenv("SECRET_STORE_BACKEND")
	if backend == "" {
		backend = "postgres"
	}
	switch backend {
	case "secret-manager":
		projectID := r.getenv("GCP_PROJECT_ID")
		if projectID == "" {
			projectID = r.getenv("GOOGLE_CLOUD_PROJECT")
		}
		if projectID == "" {
			return nil, errors.New("GCP_PROJECT_ID (or GOOGLE_CLOUD_PROJECT) must be set for Secret Manager access")
		}
		r.inner = NewSecretManagerStore(projectID, r.getenv("SECRET_MANAGER_BASE_URL"), r.httpCli, NewGCPTokenSource(r.httpCli, r.getenv))
		return r.inner, nil
	case "postgres":
		rootKey := r.getenv("SECRET_STORE_ROOT_KEY")
		if rootKey == "" {
			rootKey = r.getenv("ENCRYPTION_ROOT_KEY")
		}
		prevKey := r.getenv("SECRET_STORE_PREVIOUS_ROOT_KEY")
		keys, err := NewSecretStoreKeyRing(rootKey, prevKey)
		if err != nil {
			return nil, err
		}
		pool, err := r.poolFn(ctx)
		if err != nil {
			return nil, err
		}
		r.inner = NewPostgresSecretStore(pool, keys, r.schema)
		return r.inner, nil
	default:
		return nil, fmt.Errorf("invalid SECRET_STORE_BACKEND: %s", backend)
	}
}
