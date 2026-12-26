package secretstore

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultSecretManagerBaseURL = "https://secretmanager.googleapis.com/v1"
	defaultMetadataTokenURL     = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	defaultOAuthTokenURL        = "https://oauth2.googleapis.com/token"
	cloudPlatformScope          = "https://www.googleapis.com/auth/cloud-platform"
	maxSecretManagerBodyBytes   = 4 << 20
)

var gatewayAuthTokenSecretRoles = []string{
	"roles/secretmanager.secretAccessor",
	"roles/secretmanager.secretVersionAdder",
	"roles/secretmanager.secretVersionManager",
}

type TokenProvider func(ctx context.Context) (string, error)

type GCPSecretManagerOptions struct {
	ProjectID     string
	Location      string
	BaseURL       string
	HTTPClient    *http.Client
	TokenProvider TokenProvider
	MetadataURL   string
	Now           func() time.Time
	Getenv        func(string) string
}

type GCPSecretManagerStore struct {
	projectID     string
	location      string
	baseURL       string
	httpClient    *http.Client
	tokenProvider TokenProvider
	metadataURL   string
	now           func() time.Time
	getenv        func(string) string

	tokenMu     sync.Mutex
	cachedToken string
	tokenExpiry time.Time
}

func NewGCPSecretManagerStore(opts GCPSecretManagerOptions) *GCPSecretManagerStore {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultSecretManagerBaseURL
	}
	metadataURL := opts.MetadataURL
	if metadataURL == "" {
		metadataURL = defaultMetadataTokenURL
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &GCPSecretManagerStore{
		projectID:     opts.ProjectID,
		location:      opts.Location,
		baseURL:       baseURL,
		httpClient:    client,
		tokenProvider: opts.TokenProvider,
		metadataURL:   metadataURL,
		now:           now,
		getenv:        getenv,
	}
}

func (s *GCPSecretManagerStore) resolveProjectID() (string, error) {
	if s.projectID != "" {
		return s.projectID, nil
	}
	if p := s.getenv("GCP_PROJECT_ID"); p != "" {
		return p, nil
	}
	if p := s.getenv("GOOGLE_CLOUD_PROJECT"); p != "" {
		return p, nil
	}
	return "", errors.New("GCP_PROJECT_ID (or GOOGLE_CLOUD_PROJECT) must be set for Secret Manager access")
}

func (s *GCPSecretManagerStore) fqSecretName(projectID, name string) string {
	return "projects/" + projectID + "/secrets/" + name
}

func (s *GCPSecretManagerStore) bearerToken(ctx context.Context) (string, error) {
	if s.tokenProvider != nil {
		return s.tokenProvider(ctx)
	}
	s.tokenMu.Lock()
	if s.cachedToken != "" && s.now().Add(30*time.Second).Before(s.tokenExpiry) {
		tok := s.cachedToken
		s.tokenMu.Unlock()
		return tok, nil
	}
	s.tokenMu.Unlock()

	if credsPath := s.getenv("GOOGLE_APPLICATION_CREDENTIALS"); credsPath != "" {
		tok, exp, err := s.tokenFromServiceAccountFile(ctx, credsPath)
		if err != nil {
			return "", err
		}
		s.tokenMu.Lock()
		s.cachedToken = tok
		s.tokenExpiry = exp
		s.tokenMu.Unlock()
		return tok, nil
	}

	if envTok := s.getenv("GOOGLE_OAUTH_ACCESS_TOKEN"); envTok != "" {
		return envTok, nil
	}

	tok, exp, err := s.tokenFromMetadata(ctx)
	if err != nil {
		return "", err
	}
	s.tokenMu.Lock()
	s.cachedToken = tok
	s.tokenExpiry = exp
	s.tokenMu.Unlock()
	return tok, nil
}

type serviceAccountKeyFile struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

func (s *GCPSecretManagerStore) tokenFromServiceAccountFile(ctx context.Context, path string) (string, time.Time, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("read GOOGLE_APPLICATION_CREDENTIALS: %w", err)
	}
	var sa serviceAccountKeyFile
	if err := json.Unmarshal(raw, &sa); err != nil {
		return "", time.Time{}, fmt.Errorf("parse GOOGLE_APPLICATION_CREDENTIALS: %w", err)
	}
	if sa.ClientEmail == "" || sa.PrivateKey == "" {
		return "", time.Time{}, errors.New("GOOGLE_APPLICATION_CREDENTIALS missing client_email or private_key")
	}
	tokenURI := sa.TokenURI
	if tokenURI == "" {
		tokenURI = defaultOAuthTokenURL
	}

	block, _ := pem.Decode([]byte(sa.PrivateKey))
	if block == nil {
		return "", time.Time{}, errors.New("service account private_key is not valid PEM")
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("parse service account private_key: %w", err)
	}
	rsaKey, ok := parsedKey.(*rsa.PrivateKey)
	if !ok {
		return "", time.Time{}, errors.New("service account private_key must be RSA")
	}

	now := s.now()
	headerBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsBytes, _ := json.Marshal(map[string]any{
		"iss":   sa.ClientEmail,
		"scope": cloudPlatformScope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", time.Time{}, err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSecretManagerBodyBytes))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("OAuth token exchange HTTP %d: %s", resp.StatusCode, string(body))
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", time.Time{}, errors.New("OAuth token response missing access_token")
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	return tokenResp.AccessToken, now.Add(ttl), nil
}

func (s *GCPSecretManagerStore) tokenFromMetadata(ctx context.Context) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.metadataURL, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSecretManagerBodyBytes))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", time.Time{}, fmt.Errorf("metadata token HTTP %d: %s", resp.StatusCode, string(body))
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil || tokenResp.AccessToken == "" {
		return "", time.Time{}, errors.New("metadata token response missing access_token")
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return tokenResp.AccessToken, s.now().Add(ttl), nil
}

type gcpAPIError struct {
	status int
	body   string
}

func (e *gcpAPIError) Error() string {
	return fmt.Sprintf("Secret Manager HTTP %d: %s", e.status, e.body)
}

func isGCPStatus(err error, status int) bool {
	var apiErr *gcpAPIError
	return errors.As(err, &apiErr) && apiErr.status == status
}

func (s *GCPSecretManagerStore) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	token, err := s.bearerToken(ctx)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+"/"+strings.TrimLeft(path, "/"), bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxSecretManagerBodyBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &gcpAPIError{status: resp.StatusCode, body: string(rawResp)}
	}
	if respBody != nil && len(rawResp) > 0 {
		return json.Unmarshal(rawResp, respBody)
	}
	return nil
}

func (s *GCPSecretManagerStore) replicationSpec() map[string]any {
	if s.location != "" {
		return map[string]any{
			"userManaged": map[string]any{
				"replicas": []map[string]any{{"location": s.location}},
			},
		}
	}
	return map[string]any{"automatic": map[string]any{}}
}

type gcpSecretVersionResp struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Payload struct {
		Data string `json:"data"`
	} `json:"payload"`
}

type gcpSecretResp struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

func (s *GCPSecretManagerStore) WriteSecret(ctx context.Context, input SecretWrite) (string, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return "", err
	}
	parent := "projects/" + projectID
	secretName := s.fqSecretName(projectID, input.Name)

	createBody := map[string]any{
		"replication": s.replicationSpec(),
	}
	if input.Labels != nil {
		createBody["labels"] = input.Labels
	}
	err = s.doJSON(ctx, http.MethodPost, parent+"/secrets?secretId="+url.QueryEscape(input.Name), createBody, nil)
	if err != nil && !isGCPStatus(err, http.StatusConflict) {
		return "", err
	}

	if input.Labels != nil {
		err = s.doJSON(ctx, http.MethodPatch, secretName+"?updateMask=labels", map[string]any{
			"name":   secretName,
			"labels": input.Labels,
		}, nil)
		if err != nil {
			return "", err
		}
	}

	var version gcpSecretVersionResp
	err = s.doJSON(ctx, http.MethodPost, secretName+":addVersion", map[string]any{
		"payload": map[string]string{
			"data": base64.StdEncoding.EncodeToString([]byte(input.Value)),
		},
	}, &version)
	if err != nil {
		return "", err
	}
	if version.Name == "" {
		return "", errors.New("Secret Manager returned an unnamed version")
	}
	return version.Name, nil
}

func (s *GCPSecretManagerStore) AddSecretVersionIfExists(ctx context.Context, name, value string) (SecretVersionWriteResult, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return SecretVersionWriteResult{}, err
	}
	secretName := s.fqSecretName(projectID, name)
	var version gcpSecretVersionResp
	err = s.doJSON(ctx, http.MethodPost, secretName+":addVersion", map[string]any{
		"payload": map[string]string{
			"data": base64.StdEncoding.EncodeToString([]byte(value)),
		},
	}, &version)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return SecretVersionWriteResult{OK: false, Reason: "not_found"}, nil
		}
		return SecretVersionWriteResult{}, err
	}
	if version.Name == "" {
		return SecretVersionWriteResult{}, errors.New("Secret Manager returned an unnamed version")
	}
	return SecretVersionWriteResult{OK: true, VersionName: version.Name}, nil
}

func gcpVersionNumber(versionName string) int {
	idx := strings.LastIndex(versionName, "/versions/")
	if idx == -1 {
		return 0
	}
	n, err := strconv.Atoi(versionName[idx+len("/versions/"):])
	if err != nil {
		return 0
	}
	return n
}

func (s *GCPSecretManagerStore) listAllSecretVersions(ctx context.Context, secretName string) ([]gcpSecretVersionResp, error) {
	var all []gcpSecretVersionResp
	seenTokens := make(map[string]bool)
	pageToken := ""
	for {
		path := secretName + "/versions"
		if pageToken != "" {
			path += "?pageToken=" + url.QueryEscape(pageToken)
		}
		var page struct {
			Versions      []gcpSecretVersionResp `json:"versions"`
			NextPageToken string                 `json:"nextPageToken"`
		}
		if err := s.doJSON(ctx, http.MethodGet, path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Versions...)
		if page.NextPageToken == "" {
			return all, nil
		}
		if seenTokens[page.NextPageToken] {
			return nil, errors.New("Secret Manager returned duplicate nextPageToken")
		}
		seenTokens[page.NextPageToken] = true
		pageToken = page.NextPageToken
	}
}

func (s *GCPSecretManagerStore) destroySupersededVersions(ctx context.Context, secretName string) (int, error) {
	versions, err := s.listAllSecretVersions(ctx, secretName)
	if err != nil {
		return 0, err
	}
	var newestName string
	newestNum := -1
	for _, v := range versions {
		if v.Name == "" || v.State == "DESTROYED" {
			continue
		}
		num := gcpVersionNumber(v.Name)
		if newestName == "" || num > newestNum {
			newestName = v.Name
			newestNum = num
		}
	}
	destroyed := 0
	for _, v := range versions {
		if v.Name == "" || v.State == "DESTROYED" || v.Name == newestName {
			continue
		}
		if err := s.doJSON(ctx, http.MethodPost, v.Name+":destroy", map[string]any{}, nil); err != nil {
			return destroyed, err
		}
		destroyed++
	}
	return destroyed, nil
}

func (s *GCPSecretManagerStore) AddSecretVersionKeepingLatest(ctx context.Context, name, value string) (SubscriptionSecretVersionResult, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return SubscriptionSecretVersionResult{}, err
	}
	secretName := s.fqSecretName(projectID, name)

	var current gcpSecretVersionResp
	var latestVal string
	var hasLatest bool
	err = s.doJSON(ctx, http.MethodGet, secretName+"/versions/latest:access", nil, &current)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return SubscriptionSecretVersionResult{OK: false, Reason: "not_found"}, nil
		}
		if !isGCPStatus(err, http.StatusPreconditionFailed) && !isGCPStatus(err, http.StatusBadRequest) {
			return SubscriptionSecretVersionResult{}, err
		}
	} else if current.Payload.Data != "" {
		decoded, err := base64.StdEncoding.DecodeString(current.Payload.Data)
		if err != nil {
			return SubscriptionSecretVersionResult{}, err
		}
		latestVal = string(decoded)
		hasLatest = true
	}

	if hasLatest && latestVal == value {
		destroyed, err := s.destroySupersededVersions(ctx, secretName)
		if err != nil {
			return SubscriptionSecretVersionResult{}, err
		}
		return SubscriptionSecretVersionResult{OK: true, Changed: false, Destroyed: destroyed}, nil
	}

	var added gcpSecretVersionResp
	err = s.doJSON(ctx, http.MethodPost, secretName+":addVersion", map[string]any{
		"payload": map[string]string{
			"data": base64.StdEncoding.EncodeToString([]byte(value)),
		},
	}, &added)
	if err != nil {
		return SubscriptionSecretVersionResult{}, err
	}
	if added.Name == "" {
		return SubscriptionSecretVersionResult{}, errors.New("Secret Manager returned an unnamed version")
	}
	destroyed, err := s.destroySupersededVersions(ctx, secretName)
	if err != nil {
		return SubscriptionSecretVersionResult{}, err
	}
	return SubscriptionSecretVersionResult{
		OK:          true,
		Changed:     true,
		VersionName: added.Name,
		Destroyed:   destroyed,
	}, nil
}

func (s *GCPSecretManagerStore) SecretExists(ctx context.Context, name string) (bool, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return false, err
	}
	err = s.doJSON(ctx, http.MethodGet, s.fqSecretName(projectID, name), nil, nil)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *GCPSecretManagerStore) ReadSecret(ctx context.Context, name, version string) (string, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return "", err
	}
	if version == "" {
		version = "latest"
	}
	var resp gcpSecretVersionResp
	err = s.doJSON(ctx, http.MethodGet, s.fqSecretName(projectID, name)+"/versions/"+url.PathEscape(version)+":access", nil, &resp)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return "", &SecretNotFoundError{Message: fmt.Sprintf("secret %s version %s does not exist", name, version)}
		}
		return "", err
	}
	if resp.Payload.Data == "" {
		return "", fmt.Errorf("Secret %s has no payload", name)
	}
	decoded, err := base64.StdEncoding.DecodeString(resp.Payload.Data)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func (s *GCPSecretManagerStore) ReadSecretWithLabels(ctx context.Context, name, version string) (string, map[string]string, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return "", nil, err
	}
	if version == "" {
		version = "latest"
	}
	secretName := s.fqSecretName(projectID, name)
	var sec gcpSecretResp
	if err := s.doJSON(ctx, http.MethodGet, secretName, nil, &sec); err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return "", nil, &SecretNotFoundError{Message: fmt.Sprintf("secret %s does not exist", name)}
		}
		return "", nil, err
	}
	val, err := s.ReadSecret(ctx, name, version)
	if err != nil {
		return "", nil, err
	}
	labels := sec.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return val, labels, nil
}

func (s *GCPSecretManagerStore) ArchiveSecret(ctx context.Context, name string) (int, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return 0, err
	}
	secretName := s.fqSecretName(projectID, name)
	versions, err := s.listAllSecretVersions(ctx, secretName)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return 0, nil
		}
		return 0, err
	}
	disabled := 0
	for _, v := range versions {
		if v.State == "ENABLED" && v.Name != "" {
			if err := s.doJSON(ctx, http.MethodPost, v.Name+":disable", map[string]any{}, nil); err != nil {
				return disabled, err
			}
			disabled++
		}
	}
	return disabled, nil
}

func (s *GCPSecretManagerStore) DeleteSecret(ctx context.Context, name string) (bool, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return false, err
	}
	err = s.doJSON(ctx, http.MethodDelete, s.fqSecretName(projectID, name), nil, nil)
	if err != nil {
		if isGCPStatus(err, http.StatusNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

type gcpIAMBinding struct {
	Role      string          `json:"role"`
	Members   []string        `json:"members"`
	Condition json.RawMessage `json:"condition,omitempty"`
}

type gcpIAMPolicy struct {
	Version      int             `json:"version"`
	Bindings     []gcpIAMBinding `json:"bindings"`
	AuditConfigs json.RawMessage `json:"auditConfigs,omitempty"`
	Etag         string          `json:"etag,omitempty"`
}

func (s *GCPSecretManagerStore) ProvisionGatewayAuthSecret(ctx context.Context, gatewayID, gatewayServiceAccount string) (string, bool, error) {
	projectID, err := s.resolveProjectID()
	if err != nil {
		return "", false, err
	}
	secretID := "gateway-auth-token-" + gatewayID
	parent := "projects/" + projectID
	secretName := s.fqSecretName(projectID, secretID)

	created := true
	err = s.doJSON(ctx, http.MethodPost, parent+"/secrets?secretId="+url.QueryEscape(secretID), map[string]any{
		"replication": s.replicationSpec(),
	}, nil)
	if err != nil {
		if !isGCPStatus(err, http.StatusConflict) {
			return "", false, err
		}
		created = false
	}

	const maxIAMAttempts = 5
	member := "serviceAccount:" + gatewayServiceAccount
	for attempt := 0; attempt < maxIAMAttempts; attempt++ {
		var policy gcpIAMPolicy
		if err := s.doJSON(ctx, http.MethodGet, secretName+":getIamPolicy?options.requestedPolicyVersion=3", nil, &policy); err != nil {
			return "", false, err
		}
		mutated := false
		for _, role := range gatewayAuthTokenSecretRoles {
			idx := -1
			for i := range policy.Bindings {
				if policy.Bindings[i].Role == role && len(policy.Bindings[i].Condition) == 0 {
					idx = i
					break
				}
			}
			if idx == -1 {
				policy.Bindings = append(policy.Bindings, gcpIAMBinding{
					Role:    role,
					Members: []string{member},
				})
				mutated = true
			} else if !slices.Contains(policy.Bindings[idx].Members, member) {
				policy.Bindings[idx].Members = append(policy.Bindings[idx].Members, member)
				mutated = true
			}
		}
		if !mutated {
			return secretName, created, nil
		}
		policy.Version = 3
		err := s.doJSON(ctx, http.MethodPost, secretName+":setIamPolicy", map[string]any{
			"policy": policy,
		}, nil)
		if err == nil {
			return secretName, created, nil
		}
		if (!isGCPStatus(err, http.StatusConflict) && !isGCPStatus(err, http.StatusPreconditionFailed)) || attempt == maxIAMAttempts-1 {
			return "", false, err
		}
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
	return secretName, created, nil
}
