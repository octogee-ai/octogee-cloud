package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	K8sSATokenHeader             = "x-k8s-sa-token"
	defaultControlAudience       = "octogee-api"
	defaultControlNamespace      = "octogee"
	defaultTokenReviewCacheTTLMs = 30_000
	maxTokenReviewCacheEntries   = 1_000
	inClusterIdentityTokenPath   = "/var/run/secrets/kubernetes-api/token"
	inClusterIdentityCAPath      = "/var/run/secrets/kubernetes-api/ca.crt"
	fallbackSATokenPath          = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	fallbackSACAPath             = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	operatorKeyIssuer            = "octogee-operator-key"
	operatorTokenMaxSeconds      = 3600.0
	operatorTokenClockSkewMs     = 60_000.0
)

var (
	defaultAllowedServiceAccounts = []string{
		"octogee-api",
		"octogee-glm-controller",
		"octogee-cron",
	}
	financialMutationServiceAccounts = map[string]struct{}{
		"octogee-api":                {},
		"octogee-product-api":        {},
		"octogee-product-controller": {},
		"octogee-glm-controller":     {},
	}
	saJWTSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

type ServiceAccountReview struct {
	Authenticated bool
	Namespace     string
	SAName        string
	Audiences     []string
}

type ServiceAccountTokenReviewer func(ctx context.Context, token string) (ServiceAccountReview, error)

type OperatorIdentityVerifier interface {
	VerifyBearer(token string, nowMs int64) (actor string, operator bool, err error)
}

func IsWellFormedServiceAccountJWT(token string) bool {
	if len(token) < 40 || len(token) > 8192 {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	for _, seg := range parts {
		if !saJWTSegmentRe.MatchString(seg) {
			return false
		}
	}
	return true
}

func ParseServiceAccountUsername(username string) (namespace string, saName string, ok bool) {
	parts := strings.Split(username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" {
		return "", "", false
	}
	if parts[2] == "" || parts[3] == "" {
		return "", "", false
	}
	return parts[2], parts[3], true
}

func readFirstAvailableFile(paths []string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

type cachedReviewEntry struct {
	review ServiceAccountReview
	atMs   int64
}

func newTokenReviewClient(caPEM string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if caPEM != "" {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM([]byte(caPEM)) {
			tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func NewInClusterServiceAccountReviewer(
	getenv func(string) string,
	audience string,
	now func() int64,
	httpClient *http.Client,
) ServiceAccountTokenReviewer {
	var mu sync.Mutex
	cache := make(map[string]cachedReviewEntry)
	order := make([]string, 0)
	var inClusterClient *http.Client
	var inClusterClientCAPEM string
	reviewClient := func(caPEM string) *http.Client {
		if httpClient != nil {
			return httpClient
		}
		mu.Lock()
		defer mu.Unlock()
		if inClusterClient == nil || caPEM != inClusterClientCAPEM {
			if inClusterClient != nil {
				inClusterClient.CloseIdleConnections()
			}
			inClusterClient = newTokenReviewClient(caPEM)
			inClusterClientCAPEM = caPEM
		}
		return inClusterClient
	}

	return func(ctx context.Context, token string) (ServiceAccountReview, error) {
		sum := sha256.Sum256([]byte(token))
		hash := hex.EncodeToString(sum[:])
		current := now()

		mu.Lock()
		if cached, ok := cache[hash]; ok && current-cached.atMs < defaultTokenReviewCacheTTLMs {
			mu.Unlock()
			return cached.review, nil
		}
		mu.Unlock()

		host := getenv("KUBERNETES_SERVICE_HOST")
		port := getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return ServiceAccountReview{}, errors.New("Kubernetes TokenReview environment is not configured")
		}
		tokPath := getenv("K8S_REVIEWER_TOKEN_PATH")
		if tokPath == "" {
			tokPath = inClusterIdentityTokenPath
		}
		reviewerToken := readFirstAvailableFile([]string{tokPath, fallbackSATokenPath})
		if reviewerToken == "" {
			return ServiceAccountReview{}, errors.New("Kubernetes reviewer token unavailable")
		}
		caPath := getenv("K8S_REVIEWER_CA_PATH")
		if caPath == "" {
			caPath = inClusterIdentityCAPath
		}
		caPEM := readFirstAvailableFile([]string{caPath, fallbackSACAPath})

		cli := reviewClient(caPEM)

		reqPayload := map[string]any{
			"apiVersion": "authentication.k8s.io/v1",
			"kind":       "TokenReview",
			"spec": map[string]any{
				"token":     token,
				"audiences": []string{audience},
			},
		}
		bodyBytes, _ := json.Marshal(reqPayload)
		endpoint := fmt.Sprintf("https://%s:%s/apis/authentication.k8s.io/v1/tokenreviews", host, port)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return ServiceAccountReview{}, err
		}
		req.Header.Set("Authorization", "Bearer "+reviewerToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header["Idempotency-Key"] = nil
		resp, err := cli.Do(req)
		if err != nil {
			return ServiceAccountReview{}, err
		}
		defer resp.Body.Close()
		respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return ServiceAccountReview{}, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return ServiceAccountReview{}, fmt.Errorf("Kubernetes TokenReview failed with status %d", resp.StatusCode)
		}
		var trResp struct {
			Status *struct {
				Authenticated bool     `json:"authenticated"`
				Audiences     []string `json:"audiences"`
				User          *struct {
					Username string `json:"username"`
				} `json:"user"`
			} `json:"status"`
		}
		if err := json.Unmarshal(respBytes, &trResp); err != nil {
			return ServiceAccountReview{Authenticated: false}, nil
		}
		if trResp.Status == nil || !trResp.Status.Authenticated || trResp.Status.User == nil {
			return ServiceAccountReview{Authenticated: false}, nil
		}
		ns, sa, ok := ParseServiceAccountUsername(trResp.Status.User.Username)
		if !ok {
			return ServiceAccountReview{Authenticated: false}, nil
		}
		review := ServiceAccountReview{
			Authenticated: true,
			Namespace:     ns,
			SAName:        sa,
			Audiences:     trResp.Status.Audiences,
		}

		mu.Lock()
		if _, exists := cache[hash]; !exists {
			if len(cache) >= maxTokenReviewCacheEntries && len(order) > 0 {
				oldest := order[0]
				order = order[1:]
				delete(cache, oldest)
			}
			order = append(order, hash)
		}
		cache[hash] = cachedReviewEntry{review: review, atMs: current}
		mu.Unlock()
		return review, nil
	}
}

type Ed25519OperatorVerifier struct {
	pubKey           ed25519.PublicKey
	expectedAudience string
}

func ParseEd25519PublicKeyPEM(pemText string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("invalid operator public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	edPub, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("the operator key must be an Ed25519 public key")
	}
	return edPub, nil
}

func NewEd25519OperatorVerifier(publicKeyPEM string, expectedAudience string) (*Ed25519OperatorVerifier, error) {
	pub, err := ParseEd25519PublicKeyPEM(publicKeyPEM)
	if err != nil {
		return nil, err
	}
	return &Ed25519OperatorVerifier{
		pubKey:           pub,
		expectedAudience: strings.TrimSpace(expectedAudience),
	}, nil
}

func (v *Ed25519OperatorVerifier) VerifyBearer(token string, nowMs int64) (string, bool, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", false, errors.New("the bearer is not a JWT")
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false, err
	}
	var header map[string]any
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return "", false, err
	}
	if alg, _ := header["alg"].(string); alg != "EdDSA" {
		return "", false, errors.New("the operator token is not signed with EdDSA")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false, err
	}
	if !ed25519.Verify(v.pubKey, []byte(parts[0]+"."+parts[1]), sig) {
		return "", false, errors.New("the operator token signature does not match the operator key")
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false, err
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", false, err
	}
	if iss, _ := claims["iss"].(string); iss != operatorKeyIssuer {
		return "", false, errors.New("the operator token has the wrong issuer")
	}
	sub, _ := claims["sub"].(string)
	sub = strings.TrimSpace(sub)
	if sub == "" {
		return "", false, errors.New("the operator token names no operator")
	}
	if audRaw, hasAud := claims["aud"]; hasAud {
		audStr, ok := audRaw.(string)
		if !ok || strings.TrimSpace(audStr) == "" {
			return "", false, errors.New("the operator token has an invalid audience")
		}
		if v.expectedAudience == "" || audStr != v.expectedAudience {
			return "", false, errors.New("the operator token audience does not match")
		}
	} else {
		if v.expectedAudience != "" {
			return "", false, errors.New("the operator token has no audience")
		}
		return "", false, errors.New("operator token audience is not configured")
	}
	iat, okIat := claims["iat"].(float64)
	exp, okExp := claims["exp"].(float64)
	if !okIat || !okExp || math.IsNaN(iat) || math.IsNaN(exp) {
		return "", false, errors.New("the operator token has no lifetime")
	}
	if exp-iat > operatorTokenMaxSeconds {
		return "", false, errors.New("the operator token lives longer than an hour")
	}
	if iat*1000.0 > float64(nowMs)+operatorTokenClockSkewMs {
		return "", false, errors.New("the operator token was issued in the future")
	}
	if exp*1000.0 <= float64(nowMs) {
		return "", false, errors.New("the operator token has expired")
	}
	return sub, true, nil
}
