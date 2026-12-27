package fleetbroker

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

type BlobSignedURLInput struct {
	Action            string
	GCSPath           string
	ContentType       string
	ContentMD5        string
	ContentLength     *int64
	IfGenerationMatch string
	Generation        string
}

type BlobSignedURL struct {
	URL             string            `json:"url"`
	Method          string            `json:"method"`
	GCSPath         string            `json:"gcsPath"`
	ExpiresAt       string            `json:"expiresAt"`
	RequiredHeaders map[string]string `json:"requiredHeaders,omitempty"`
	Storage         string            `json:"storage,omitempty"`
}

type BlobMetadata struct {
	ContentType string `json:"contentType,omitempty"`
	TimeCreated string `json:"timeCreated,omitempty"`
	Size        string `json:"size"`
	Generation  string `json:"generation,omitempty"`
	MD5Hash     string `json:"md5Hash,omitempty"`
	Storage     string `json:"storage,omitempty"`
}

type BlobObject struct {
	Bytes    []byte
	Revision string
}

type BlobStore interface {
	Save(ctx context.Context, key string, data []byte, contentType string, ifGenerationMatch string) error
	Download(ctx context.Context, key string) (*BlobObject, error)
	Move(ctx context.Context, from, to string) error
	Delete(ctx context.Context, key, generation string) error
	DeletePrefix(ctx context.Context, prefix string) error
	ListPrefix(ctx context.Context, prefix string) ([]string, error)
	Metadata(ctx context.Context, key string) (*BlobMetadata, error)
	SignedURL(ctx context.Context, input BlobSignedURLInput, expiresAt time.Time) (*BlobSignedURL, error)
}

type BlobStreamStore interface {
	SaveStream(ctx context.Context, key string, body io.Reader, size int64, contentType string, ifGenerationMatch string) error
	OpenStream(ctx context.Context, key string) (io.ReadCloser, int64, error)
}

var (
	ErrBlobNotFound           = errors.New("blob not found")
	ErrBlobPreconditionFailed = errors.New("blob precondition failed")
)

type SignBlobFunc func(ctx context.Context, stringToSign string) ([]byte, error)

type GCSClientOptions struct {
	Bucket            string
	ServiceAccount    string
	PrivateKeyPEM     string
	SignBlob          SignBlobFunc
	TokenProvider     func(ctx context.Context) (string, error)
	HTTPClient        *http.Client
	StorageAPIBaseURL string
	UploadAPIBaseURL  string
	IAMBaseURL        string
	MetadataBaseURL   string
	SignedHost        string
	Now               func() time.Time
}

type GCSBlobStore struct {
	bucket            string
	serviceAccount    string
	privateKey        *rsa.PrivateKey
	signBlob          SignBlobFunc
	tokenProvider     func(ctx context.Context) (string, error)
	httpClient        *http.Client
	storageAPIBaseURL string
	uploadAPIBaseURL  string
	iamBaseURL        string
	metadataBaseURL   string
	signedHost        string
	now               func() time.Time

	tokenMu     sync.Mutex
	cachedToken string
	tokenExp    time.Time

	signerMu          sync.Mutex
	cachedSignerEmail string
}

func ParseRSAPrivateKeyPEM(pemData string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return nil, errors.New("invalid PEM private key")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rsaKey, ok := key.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
		return nil, errors.New("private key is not RSA")
	}
	if rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rsaKey, nil
	}
	return nil, errors.New("failed to parse RSA private key")
}

func NewGCSBlobStoreFromEnv(client *http.Client) (*GCSBlobStore, error) {
	bucket := strings.TrimSpace(os.Getenv("BLOB_GCS_BUCKET"))
	if bucket == "" {
		bucket = strings.TrimSpace(os.Getenv("WORKSPACE_BLOB_BUCKET"))
	}
	if bucket == "" {
		bucket = strings.TrimSpace(os.Getenv("GCS_BUCKET"))
	}
	if bucket == "" {
		return nil, errors.New("BLOB_GCS_BUCKET is required")
	}
	opts := GCSClientOptions{
		Bucket:         bucket,
		ServiceAccount: strings.TrimSpace(os.Getenv("GCS_SIGNER_SERVICE_ACCOUNT")),
		HTTPClient:     client,
	}
	if credsPath := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); credsPath != "" {
		if raw, err := os.ReadFile(credsPath); err == nil {
			var sa struct {
				ClientEmail string `json:"client_email"`
				PrivateKey  string `json:"private_key"`
			}
			if json.Unmarshal(raw, &sa) == nil {
				if opts.ServiceAccount == "" && sa.ClientEmail != "" {
					opts.ServiceAccount = sa.ClientEmail
				}
				if sa.PrivateKey != "" {
					opts.PrivateKeyPEM = sa.PrivateKey
				}
			}
		}
	}
	return NewGCSBlobStore(opts)
}

func NewGCSBlobStore(opts GCSClientOptions) (*GCSBlobStore, error) {
	if strings.TrimSpace(opts.Bucket) == "" {
		return nil, errors.New("bucket name is required")
	}
	var priv *rsa.PrivateKey
	if strings.TrimSpace(opts.PrivateKeyPEM) != "" {
		parsed, err := ParseRSAPrivateKeyPEM(opts.PrivateKeyPEM)
		if err != nil {
			return nil, err
		}
		priv = parsed
	}
	client := opts.HTTPClient
	if client == nil {
		client = defaultBlobClient()
	}
	storageAPI := strings.TrimRight(opts.StorageAPIBaseURL, "/")
	if storageAPI == "" {
		storageAPI = "https://storage.googleapis.com/storage/v1"
	}
	uploadAPI := strings.TrimRight(opts.UploadAPIBaseURL, "/")
	if uploadAPI == "" {
		uploadAPI = "https://storage.googleapis.com/upload/storage/v1"
	}
	iamAPI := strings.TrimRight(opts.IAMBaseURL, "/")
	if iamAPI == "" {
		iamAPI = "https://iamcredentials.googleapis.com/v1"
	}
	metaURL := strings.TrimRight(opts.MetadataBaseURL, "/")
	if metaURL == "" {
		metaURL = "http://metadata.google.internal/computeMetadata/v1"
	}
	signedHost := opts.SignedHost
	if signedHost == "" {
		signedHost = "storage.googleapis.com"
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &GCSBlobStore{
		bucket:            opts.Bucket,
		serviceAccount:    opts.ServiceAccount,
		privateKey:        priv,
		signBlob:          opts.SignBlob,
		tokenProvider:     opts.TokenProvider,
		httpClient:        client,
		storageAPIBaseURL: storageAPI,
		uploadAPIBaseURL:  uploadAPI,
		iamBaseURL:        iamAPI,
		metadataBaseURL:   metaURL,
		signedHost:        signedHost,
		now:               now,
	}, nil
}

func (g *GCSBlobStore) accessToken(ctx context.Context) (string, error) {
	if g.tokenProvider != nil {
		return g.tokenProvider(ctx)
	}
	g.tokenMu.Lock()
	if g.cachedToken != "" && g.now().Add(30*time.Second).Before(g.tokenExp) {
		tok := g.cachedToken
		g.tokenMu.Unlock()
		return tok, nil
	}
	g.tokenMu.Unlock()

	if g.privateKey != nil && g.serviceAccount != "" {
		tok, exp, err := g.exchangeJWTAssertion(ctx)
		if err != nil {
			return "", err
		}
		g.tokenMu.Lock()
		g.cachedToken = tok
		g.tokenExp = exp
		g.tokenMu.Unlock()
		return tok, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.metadataBaseURL+"/instance/service-accounts/default/token", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &tokResp); err != nil || tokResp.AccessToken == "" {
		return "", errors.New("invalid metadata token response")
	}
	exp := g.now().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	g.tokenMu.Lock()
	g.cachedToken = tokResp.AccessToken
	g.tokenExp = exp
	g.tokenMu.Unlock()
	return tokResp.AccessToken, nil
}

func (g *GCSBlobStore) exchangeJWTAssertion(ctx context.Context) (string, time.Time, error) {
	now := g.now()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss":   g.serviceAccount,
		"scope": "https://www.googleapis.com/auth/devstorage.read_write https://www.googleapis.com/auth/iam",
		"aud":   "https://oauth2.googleapis.com/token",
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	unsigned := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", time.Time{}, err
	}
	assertion := unsigned + "." + base64.RawURLEncoding.EncodeToString(sig)
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
	form.Set("assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("oauth token status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.AccessToken == "" {
		return "", time.Time{}, errors.New("invalid oauth token response")
	}
	return out.AccessToken, now.Add(time.Duration(out.ExpiresIn) * time.Second), nil
}

func (g *GCSBlobStore) resolveSignerEmail(ctx context.Context) (string, error) {
	if g.serviceAccount != "" {
		return g.serviceAccount, nil
	}
	g.signerMu.Lock()
	if g.cachedSignerEmail != "" {
		email := g.cachedSignerEmail
		g.signerMu.Unlock()
		return email, nil
	}
	g.signerMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.metadataBaseURL+"/instance/service-accounts/default/email", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata email status %d", resp.StatusCode)
	}
	email := strings.TrimSpace(string(raw))
	if email == "" {
		return "", errors.New("empty metadata service account email")
	}
	g.signerMu.Lock()
	g.cachedSignerEmail = email
	g.signerMu.Unlock()
	return email, nil
}

func (g *GCSBlobStore) signPayload(ctx context.Context, signerEmail, stringToSign string) ([]byte, error) {
	if g.signBlob != nil {
		return g.signBlob(ctx, stringToSign)
	}
	if g.privateKey != nil {
		digest := sha256.Sum256([]byte(stringToSign))
		return rsa.SignPKCS1v15(rand.Reader, g.privateKey, crypto.SHA256, digest[:])
	}
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{
		"payload": base64.StdEncoding.EncodeToString([]byte(stringToSign)),
	})
	endpoint := g.iamBaseURL + "/projects/-/serviceAccounts/" + url.PathEscape(signerEmail) + ":signBlob"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("iam signBlob status %d", resp.StatusCode)
	}
	var out struct {
		SignedBlob string `json:"signedBlob"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.SignedBlob == "" {
		return nil, errors.New("invalid signBlob response")
	}
	return base64.StdEncoding.DecodeString(out.SignedBlob)
}

func gcsEncodePathSegment(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(url.QueryEscape(p), "+", "%20")
	}
	return strings.Join(parts, "/")
}

func gcsQueryEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func (g *GCSBlobStore) SignedURL(ctx context.Context, input BlobSignedURLInput, expiresAt time.Time) (*BlobSignedURL, error) {
	if input.ContentLength != nil && (*input.ContentLength < 0 || input.Action != "write") {
		return nil, errors.New("invalid signed URL content length")
	}
	signerEmail, err := g.resolveSignerEmail(ctx)
	if err != nil {
		return nil, err
	}
	now := g.now().UTC()
	expSec := int64(expiresAt.Sub(now).Seconds())
	if expSec < 1 {
		expSec = 1
	}
	if expSec > 604800 {
		expSec = 604800
	}
	method := http.MethodGet
	if input.Action == "write" {
		method = http.MethodPut
	}
	requiredHeaders := map[string]string{}
	headersMap := map[string]string{
		"host": g.signedHost,
	}
	if input.Action == "write" && input.ContentType != "" {
		headersMap["content-type"] = input.ContentType
	}
	if input.ContentMD5 != "" {
		headersMap["content-md5"] = input.ContentMD5
		requiredHeaders["content-md5"] = input.ContentMD5
	}
	if input.ContentLength != nil {
		val := strconv.FormatInt(*input.ContentLength, 10)
		headersMap["content-length"] = val
		requiredHeaders["content-length"] = val
	}
	if input.IfGenerationMatch != "" {
		headersMap["x-goog-if-generation-match"] = input.IfGenerationMatch
		requiredHeaders["x-goog-if-generation-match"] = input.IfGenerationMatch
	}

	headerNames := make([]string, 0, len(headersMap))
	for k := range headersMap {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames)
	var canonicalHeaders strings.Builder
	for _, k := range headerNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(headersMap[k]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")

	dateStamp := now.Format("20060102")
	timestamp := now.Format("20060102T150405Z")
	scope := dateStamp + "/auto/storage/goog4_request"
	credential := signerEmail + "/" + scope

	queryParams := map[string]string{
		"X-Goog-Algorithm":     "GOOG4-RSA-SHA256",
		"X-Goog-Credential":    credential,
		"X-Goog-Date":          timestamp,
		"X-Goog-Expires":       strconv.FormatInt(expSec, 10),
		"X-Goog-SignedHeaders": signedHeaders,
	}
	if input.Generation != "" {
		queryParams["generation"] = input.Generation
	}
	qKeys := make([]string, 0, len(queryParams))
	for k := range queryParams {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	qParts := make([]string, 0, len(qKeys))
	for _, k := range qKeys {
		qParts = append(qParts, gcsQueryEscape(k)+"="+gcsQueryEscape(queryParams[k]))
	}
	canonicalQuery := strings.Join(qParts, "&")
	canonicalURI := "/" + g.bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(input.GCSPath, "/"))

	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		"UNSIGNED-PAYLOAD",
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"GOOG4-RSA-SHA256",
		timestamp,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	sigBytes, err := g.signPayload(ctx, signerEmail, stringToSign)
	if err != nil {
		return nil, err
	}
	signedURL := "https://" + g.signedHost + canonicalURI + "?" + canonicalQuery + "&X-Goog-Signature=" + hex.EncodeToString(sigBytes)

	out := &BlobSignedURL{
		URL:       signedURL,
		Method:    method,
		GCSPath:   input.GCSPath,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		Storage:   "gcs",
	}
	if len(requiredHeaders) > 0 {
		out.RequiredHeaders = requiredHeaders
	}
	return out, nil
}

func (g *GCSBlobStore) Metadata(ctx context.Context, key string) (*BlobMetadata, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrBlobNotFound
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gcs metadata status %d", resp.StatusCode)
	}
	var doc struct {
		ContentType string `json:"contentType"`
		TimeCreated string `json:"timeCreated"`
		Size        string `json:"size"`
		Generation  string `json:"generation"`
		MD5Hash     string `json:"md5Hash"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return &BlobMetadata{
		ContentType: doc.ContentType, TimeCreated: doc.TimeCreated, Size: doc.Size,
		Generation: doc.Generation,
		MD5Hash:    doc.MD5Hash,
		Storage:    "gcs",
	}, nil
}

func (g *GCSBlobStore) Save(ctx context.Context, key string, data []byte, contentType string, ifGenerationMatch string) error {
	return g.save(ctx, g.httpClient, key, bytes.NewReader(data), int64(len(data)), contentType, ifGenerationMatch)
}

func (g *GCSBlobStore) SaveStream(ctx context.Context, key string, body io.Reader, size int64, contentType string, ifGenerationMatch string) error {
	return g.save(ctx, withoutBodyTimeout(g.httpClient), key, body, size, contentType, ifGenerationMatch)
}

func (g *GCSBlobStore) save(ctx context.Context, client *http.Client, key string, body io.Reader, size int64, contentType string, ifGenerationMatch string) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("uploadType", "media")
	q.Set("name", key)
	if ifGenerationMatch != "" {
		q.Set("ifGenerationMatch", ifGenerationMatch)
	}
	endpoint := g.uploadAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+tok)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return ErrBlobPreconditionFailed
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gcs save status %d", resp.StatusCode)
	}
	return nil
}

func (g *GCSBlobStore) OpenStream(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, 0, err
	}
	endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(key) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	return openBlobResponse(withoutBodyTimeout(g.httpClient).Do(req))
}

func defaultBlobClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}
}

func withoutBodyTimeout(client *http.Client) *http.Client {
	streaming := *client
	streaming.Timeout = 0
	return &streaming
}

func openBlobResponse(resp *http.Response, err error) (io.ReadCloser, int64, error) {
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, 0, ErrBlobNotFound
		}
		return nil, 0, fmt.Errorf("blob open status %d", resp.StatusCode)
	}
	return resp.Body, resp.ContentLength, nil
}

func (g *GCSBlobStore) Download(ctx context.Context, key string) (*BlobObject, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(key) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gcs download status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &BlobObject{Bytes: raw, Revision: strings.TrimSpace(resp.Header.Get("X-Goog-Generation"))}, nil
}

func (g *GCSBlobStore) Move(ctx context.Context, from, to string) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(from) + "/rewriteTo/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(to)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gcs move rewrite status %d", resp.StatusCode)
	}
	return g.Delete(ctx, from, "")
}

func (g *GCSBlobStore) Delete(ctx context.Context, key, generation string) error {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return err
	}
	endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(key)
	if generation != "" {
		endpoint += "?ifGenerationMatch=" + url.QueryEscape(generation)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && generation == "" {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gcs delete status %d", resp.StatusCode)
	}
	return nil
}

func (g *GCSBlobStore) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	tok, err := g.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	pageToken := ""
	for {
		q := url.Values{}
		q.Set("prefix", prefix)
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		endpoint := g.storageAPIBaseURL + "/b/" + url.PathEscape(g.bucket) + "/o?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := g.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("gcs list status %d", resp.StatusCode)
		}
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			out = append(out, item.Name)
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return out, nil
}

func (g *GCSBlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	keys, err := g.ListPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(8)
	for _, k := range keys {
		eg.Go(func() error {
			return g.Delete(egCtx, k, "")
		})
	}
	return eg.Wait()
}

type S3BlobStoreOptions struct {
	Endpoint        string
	PublicEndpoint  string
	Bucket          string
	WorkspaceBucket string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	HTTPClient      *http.Client
	Now             func() time.Time
}

type S3BlobStore struct {
	endpoint        string
	publicEndpoint  string
	bucket          string
	workspaceBucket string
	region          string
	accessKeyID     string
	secretAccessKey string
	httpClient      *http.Client
	now             func() time.Time
}

func NewS3BlobStore(opts S3BlobStoreOptions) (*S3BlobStore, error) {
	if opts.Bucket == "" || opts.WorkspaceBucket == "" {
		return nil, errors.New("S3 bucket and workspaceBucket are required")
	}
	if opts.Bucket == opts.WorkspaceBucket {
		return nil, errors.New("mutable workspace blobs need a separate unversioned S3 bucket")
	}
	region := opts.Region
	if region == "" {
		region = "us-east-1"
	}
	pub := opts.PublicEndpoint
	if pub == "" {
		pub = opts.Endpoint
	}
	client := opts.HTTPClient
	if client == nil {
		client = defaultBlobClient()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &S3BlobStore{
		endpoint:        strings.TrimRight(opts.Endpoint, "/"),
		publicEndpoint:  strings.TrimRight(pub, "/"),
		bucket:          opts.Bucket,
		workspaceBucket: opts.WorkspaceBucket,
		region:          region,
		accessKeyID:     opts.AccessKeyID,
		secretAccessKey: opts.SecretAccessKey,
		httpClient:      client,
		now:             now,
	}, nil
}

func (s *S3BlobStore) bucketFor(key string) string {
	parts := strings.SplitN(key, "/", 3)
	if len(parts) >= 3 && parts[0] == "customers" && parts[2] != "projects" && !strings.HasPrefix(parts[2], "projects/") {
		return s.workspaceBucket
	}
	return s.bucket
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func (s *S3BlobStore) SignedURL(_ context.Context, input BlobSignedURLInput, expiresAt time.Time) (*BlobSignedURL, error) {
	if input.ContentLength != nil && (*input.ContentLength < 0 || input.Action != "write") {
		return nil, errors.New("invalid signed URL content length")
	}
	u, err := url.Parse(s.publicEndpoint)
	if err != nil {
		return nil, err
	}
	bucket := s.bucketFor(input.GCSPath)
	now := s.now().UTC()
	expSec := int64(expiresAt.Sub(now).Seconds())
	if expSec < 1 {
		expSec = 1
	}
	method := http.MethodGet
	if input.Action == "write" {
		method = http.MethodPut
	}

	requiredHeaders := map[string]string{}
	headers := map[string]string{
		"host": u.Host,
	}
	if input.Action == "write" {
		if input.ContentMD5 != "" {
			headers["content-md5"] = input.ContentMD5
			requiredHeaders["content-md5"] = input.ContentMD5
		}
		if input.ContentType != "" {
			headers["content-type"] = input.ContentType
			requiredHeaders["content-type"] = input.ContentType
		}
		if input.ContentLength != nil {
			cl := strconv.FormatInt(*input.ContentLength, 10)
			headers["content-length"] = cl
			requiredHeaders["content-length"] = cl
		}
		if input.IfGenerationMatch != "" {
			if input.IfGenerationMatch == "0" {
				headers["if-none-match"] = "*"
				requiredHeaders["if-none-match"] = "*"
			} else {
				headers["if-match"] = input.IfGenerationMatch
				requiredHeaders["if-match"] = input.IfGenerationMatch
			}
		}
	}

	hNames := make([]string, 0, len(headers))
	for k := range headers {
		hNames = append(hNames, k)
	}
	sort.Strings(hNames)
	var canonicalHeaders strings.Builder
	for _, k := range hNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(headers[k]))
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(hNames, ";")

	dateStamp := now.Format("20060102")
	timestamp := now.Format("20060102T150405Z")
	scope := dateStamp + "/" + s.region + "/s3/aws4_request"

	qp := map[string]string{
		"X-Amz-Algorithm":     "AWS4-HMAC-SHA256",
		"X-Amz-Credential":    s.accessKeyID + "/" + scope,
		"X-Amz-Date":          timestamp,
		"X-Amz-Expires":       strconv.FormatInt(expSec, 10),
		"X-Amz-SignedHeaders": signedHeaders,
	}
	if input.Action == "read" && input.Generation != "" {
		qp["versionId"] = input.Generation
	}
	qKeys := make([]string, 0, len(qp))
	for k := range qp {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	qParts := make([]string, 0, len(qKeys))
	for _, k := range qKeys {
		qParts = append(qParts, gcsQueryEscape(k)+"="+gcsQueryEscape(qp[k]))
	}
	canonicalQuery := strings.Join(qParts, "&")
	canonicalURI := strings.TrimRight(u.Path, "/") + "/" + bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(input.GCSPath, "/"))

	canonicalReq := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		"UNSIGNED-PAYLOAD",
	}, "\n")
	reqDigest := sha256.Sum256([]byte(canonicalReq))
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		timestamp,
		scope,
		hex.EncodeToString(reqDigest[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.secretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, strToSign))

	signedURL := u.Scheme + "://" + u.Host + canonicalURI + "?" + canonicalQuery + "&X-Amz-Signature=" + sig
	out := &BlobSignedURL{
		URL:       signedURL,
		Method:    method,
		GCSPath:   input.GCSPath,
		ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		Storage:   "s3",
	}
	if len(requiredHeaders) > 0 {
		out.RequiredHeaders = requiredHeaders
	}
	return out, nil
}

func (s *S3BlobStore) Save(ctx context.Context, key string, data []byte, contentType string, ifGenerationMatch string) error {
	sum := md5.Sum(data)
	payload := sha256.Sum256(data)
	return s.put(ctx, s.httpClient, key, bytes.NewReader(data), int64(len(data)), contentType, ifGenerationMatch, base64.StdEncoding.EncodeToString(sum[:]), hex.EncodeToString(payload[:]))
}

func (s *S3BlobStore) SaveStream(ctx context.Context, key string, body io.Reader, size int64, contentType string, ifGenerationMatch string) error {
	return s.put(ctx, withoutBodyTimeout(s.httpClient), key, body, size, contentType, ifGenerationMatch, "", "UNSIGNED-PAYLOAD")
}

func (s *S3BlobStore) put(ctx context.Context, client *http.Client, key string, body io.Reader, size int64, contentType, ifGenerationMatch, contentMD5, payloadHash string) error {
	bucket := s.bucketFor(key)
	endpoint := s.endpoint + "/" + bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(key, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req.Header.Set("Content-Type", contentType)
	if contentMD5 != "" {
		req.Header.Set("Content-MD5", contentMD5)
	}
	if ifGenerationMatch == "0" {
		req.Header.Set("If-None-Match", "*")
	} else if ifGenerationMatch != "" {
		req.Header.Set("If-Match", ifGenerationMatch)
	}
	s.signRequestPayload(req, payloadHash)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPreconditionFailed || resp.StatusCode == http.StatusConflict {
		return ErrBlobPreconditionFailed
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 save status %d", resp.StatusCode)
	}
	return nil
}

func (s *S3BlobStore) OpenStream(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	endpoint := s.endpoint + "/" + s.bucketFor(key) + "/" + gcsEncodePathSegment(strings.TrimLeft(key, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	s.signRequestHeaders(req, nil)
	return openBlobResponse(withoutBodyTimeout(s.httpClient).Do(req))
}

func (s *S3BlobStore) Download(ctx context.Context, key string) (*BlobObject, error) {
	bucket := s.bucketFor(key)
	endpoint := s.endpoint + "/" + bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(key, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.signRequestHeaders(req, nil)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 download status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &BlobObject{Bytes: raw, Revision: resp.Header.Get("ETag")}, nil
}

func (s *S3BlobStore) Move(ctx context.Context, from, to string) error {
	obj, err := s.Download(ctx, from)
	if err != nil {
		return err
	}
	if obj == nil {
		return ErrBlobNotFound
	}
	if err := s.Save(ctx, to, obj.Bytes, "application/octet-stream", ""); err != nil {
		return err
	}
	return s.Delete(ctx, from, "")
}

func (s *S3BlobStore) Delete(ctx context.Context, key, generation string) error {
	bucket := s.bucketFor(key)
	endpoint := s.endpoint + "/" + bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(key, "/"))
	if generation != "" {
		endpoint += "?versionId=" + url.QueryEscape(generation)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	s.signRequestHeaders(req, nil)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("s3 delete status %d", resp.StatusCode)
	}
	return nil
}

func (s *S3BlobStore) Metadata(ctx context.Context, key string) (*BlobMetadata, error) {
	bucket := s.bucketFor(key)
	endpoint := s.endpoint + "/" + bucket + "/" + gcsEncodePathSegment(strings.TrimLeft(key, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return nil, err
	}
	s.signRequestHeaders(req, nil)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrBlobNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("s3 head status %d", resp.StatusCode)
	}
	created := ""
	if when, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		created = when.UTC().Format(time.RFC3339Nano)
	}
	generation := resp.Header.Get("x-amz-version-id")
	if generation == "null" {
		generation = ""
	}
	var checksum string
	if tag := resp.Header.Get("ETag"); len(tag) == 34 && tag[0] == '"' && tag[33] == '"' {
		if digest, err := hex.DecodeString(tag[1:33]); err == nil {
			checksum = base64.StdEncoding.EncodeToString(digest)
		}
	}
	return &BlobMetadata{
		ContentType: resp.Header.Get("Content-Type"), TimeCreated: created, Size: resp.Header.Get("Content-Length"),
		Generation: generation, MD5Hash: checksum,
		Storage: "s3",
	}, nil
}

func (s *S3BlobStore) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	if prefix == "" || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "../") {
		return nil, errors.New("invalid object prefix")
	}
	bucket := s.bucketFor(prefix)
	result := []string{}
	query := url.Values{"list-type": {"2"}, "prefix": {prefix}}
	seen := map[string]bool{}
	for {
		target := s.endpoint + "/" + bucket + "?" + strings.ReplaceAll(query.Encode(), "+", "%20")
		req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
		if err != nil {
			return nil, err
		}
		s.signRequestHeaders(req, nil)
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents  []struct{ Key string } `xml:"Contents"`
			Truncated bool                   `xml:"IsTruncated"`
			Next      string                 `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&page)
		resp.Body.Close()
		if resp.StatusCode != 200 || err != nil {
			return nil, fmt.Errorf("s3 list failed, status %d", resp.StatusCode)
		}
		for _, item := range page.Contents {
			if !strings.HasPrefix(item.Key, prefix) || s.bucketFor(item.Key) != bucket {
				return nil, errors.New("s3 listing outside requested prefix")
			}
			result = append(result, item.Key)
		}
		if !page.Truncated {
			return result, nil
		}
		if page.Next == "" || seen[page.Next] {
			return nil, errors.New("s3 invalid page token")
		}
		seen[page.Next] = true
		query.Set("continuation-token", page.Next)
	}
}

func (s *S3BlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return errors.New("object deletion requires a directory prefix")
	}
	names, err := s.ListPrefix(ctx, prefix)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(8)
	for _, name := range names {
		eg.Go(func() error {
			return s.Delete(egCtx, name, "")
		})
	}
	return eg.Wait()
}

func (s *S3BlobStore) signRequestHeaders(req *http.Request, body []byte) {
	payloadHash := sha256.Sum256(body)
	s.signRequestPayload(req, hex.EncodeToString(payloadHash[:]))
}

func (s *S3BlobStore) signRequestPayload(req *http.Request, payloadHex string) {
	now := s.now().UTC()
	timestamp := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("x-amz-date", timestamp)
	req.Header.Set("x-amz-content-sha256", payloadHex)

	scope := dateStamp + "/" + s.region + "/s3/aws4_request"
	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", req.URL.Host, payloadHex, timestamp)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalReq := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.RawQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHex,
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonicalReq))
	strToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		timestamp,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+s.secretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, s.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, strToSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.accessKeyID, scope, signedHeaders, sig))
}
