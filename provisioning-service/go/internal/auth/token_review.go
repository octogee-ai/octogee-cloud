package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ReviewResult struct {
	Authenticated  bool
	Namespace      string
	ServiceAccount string
}

type Reviewer func(ctx context.Context, token string) (ReviewResult, error)

type TokenReviewerOptions struct {
	URL             string
	Audience        string
	ReviewerToken   func(ctx context.Context) (string, error)
	CA              []byte
	Now             func() time.Time
	CacheTTL        time.Duration
	CacheMaxEntries int
	HTTPClient      *http.Client
}

type cachedReview struct {
	result ReviewResult
	at     time.Time
}

func ParseTokenReview(body any, audience string) ReviewResult {
	root, ok := body.(map[string]any)
	if !ok || root == nil {
		return ReviewResult{}
	}
	status, ok := root["status"].(map[string]any)
	if !ok || status == nil {
		return ReviewResult{}
	}
	auth, ok := status["authenticated"].(bool)
	if !ok || !auth {
		return ReviewResult{}
	}
	audiences, ok := status["audiences"].([]any)
	if !ok {
		return ReviewResult{}
	}
	matchedAudience := false
	for _, a := range audiences {
		if s, ok := a.(string); ok && s == audience {
			matchedAudience = true
			break
		}
	}
	if !matchedAudience {
		return ReviewResult{}
	}
	user, ok := status["user"].(map[string]any)
	if !ok || user == nil {
		return ReviewResult{}
	}
	username, ok := user["username"].(string)
	if !ok {
		return ReviewResult{}
	}
	parts := strings.Split(username, ":")
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" || parts[2] == "" || parts[3] == "" {
		return ReviewResult{}
	}
	return ReviewResult{
		Authenticated:  true,
		Namespace:      parts[2],
		ServiceAccount: parts[3],
	}
}

func NewTokenReviewer(opts TokenReviewerOptions) (Reviewer, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	maxEntries := opts.CacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = 1000
	}

	client := opts.HTTPClient
	if client == nil {
		var tlsCfg *tls.Config
		if len(opts.CA) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(opts.CA) {
				return nil, fmt.Errorf("token review CA does not contain valid PEM certificates")
			}
			tlsCfg = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
		transport := &http.Transport{
			MaxIdleConns:        128,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
			TLSClientConfig:     tlsCfg,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
		}
		client = &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		}
	}

	var mu sync.Mutex
	cache := make(map[string]cachedReview)
	order := make([]string, 0, maxEntries)

	return func(ctx context.Context, token string) (ReviewResult, error) {
		sum := sha256.Sum256([]byte(token))
		key := hex.EncodeToString(sum[:])

		mu.Lock()
		if entry, ok := cache[key]; ok {
			if nowFn().Sub(entry.at) < ttl {
				mu.Unlock()
				return entry.result, nil
			}
			delete(cache, key)
		}
		mu.Unlock()

		reviewerBearer, err := opts.ReviewerToken(ctx)
		if err != nil {
			return ReviewResult{}, err
		}
		reqBody, err := json.Marshal(map[string]any{
			"apiVersion": "authentication.k8s.io/v1",
			"kind":       "TokenReview",
			"spec": map[string]any{
				"token":     token,
				"audiences": []string{opts.Audience},
			},
		})
		if err != nil {
			return ReviewResult{}, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", opts.URL, bytes.NewReader(reqBody))
		if err != nil {
			return ReviewResult{}, err
		}
		req.Header.Set("Authorization", "Bearer "+reviewerBearer)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return ReviewResult{}, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return ReviewResult{}, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return ReviewResult{}, fmt.Errorf("TokenReview answered HTTP %d", resp.StatusCode)
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return ReviewResult{}, fmt.Errorf("TokenReview answered a body that is not JSON")
		}
		result := ParseTokenReview(parsed, opts.Audience)
		if result.Authenticated {
			mu.Lock()
			if len(cache) >= maxEntries && len(order) > 0 {
				oldest := order[0]
				order = order[1:]
				delete(cache, oldest)
			}
			if _, exists := cache[key]; !exists {
				order = append(order, key)
			}
			cache[key] = cachedReview{result: result, at: nowFn()}
			mu.Unlock()
		}
		return result, nil
	}, nil
}
