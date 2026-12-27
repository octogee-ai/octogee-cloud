package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	TenantTokenAudience        = "octogee-api"
	CredentialTokenAudience    = "octogee-api-gateway-credentials"
	SidecarBrokerTokenAudience = "octogee-api-sidecar-broker"
	defaultBrokerTimeout       = 30 * time.Second
	identityTokenCacheTTL      = 45 * time.Minute
)

type BrokerCapability string

const (
	BrokerCapabilityCredential BrokerCapability = "credential"
	BrokerCapabilitySidecar    BrokerCapability = "sidecar"
)

type capabilitySpec struct {
	audience string
	header   string
}

var brokerCapabilities = map[BrokerCapability]capabilitySpec{
	BrokerCapabilityCredential: {audience: CredentialTokenAudience, header: "x-octogee-gateway-credential-token"},
	BrokerCapabilitySidecar:    {audience: SidecarBrokerTokenAudience, header: "x-octogee-sidecar-broker-token"},
}

type cachedIdentityToken struct {
	token     string
	expiresAt time.Time
}

type BrokerTokenCache struct {
	mu      sync.Mutex
	entries map[string]cachedIdentityToken
}

func (c *BrokerTokenCache) Get(audience string, now time.Time) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[audience]
	if !ok || !now.Before(entry.expiresAt) {
		return "", false
	}
	return entry.token, true
}

func (c *BrokerTokenCache) Put(audience, token string, expiresAt time.Time) {
	if c == nil || token == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cachedIdentityToken{}
	}
	c.entries[audience] = cachedIdentityToken{token: token, expiresAt: expiresAt}
}

func (c *BrokerTokenCache) Invalidate(audiences ...string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, aud := range audiences {
		delete(c.entries, aud)
	}
}

type BrokerClientDeps struct {
	GatewayID     string
	APIUrl        string
	Metadata      MetadataClient
	HTTPClient    HTTPDoer
	BrokerTimeout time.Duration
	TokenCache    *BrokerTokenCache
	Now           func() time.Time
}

type BrokerPostOptions struct {
	Headers    map[string]string
	Capability BrokerCapability
}

func brokerNow(deps BrokerClientDeps) time.Time {
	if deps.Now != nil {
		return deps.Now()
	}
	return time.Now()
}

func fetchBrokerTokens(ctx context.Context, deps BrokerClientDeps, capAudience string, bypassCache bool) (string, string, bool, error) {
	now := brokerNow(deps)
	var (
		tenantToken, capToken   string
		tenantCached, capCached bool
		errTenant, errCap       error
		wg                      sync.WaitGroup
	)
	if !bypassCache {
		tenantToken, tenantCached = deps.TokenCache.Get(TenantTokenAudience, now)
		capToken, capCached = deps.TokenCache.Get(capAudience, now)
	}
	if !tenantCached {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tenantToken, errTenant = deps.Metadata.IdentityToken(ctx, TenantTokenAudience)
			if errTenant == nil {
				deps.TokenCache.Put(TenantTokenAudience, tenantToken, now.Add(identityTokenCacheTTL))
			}
		}()
	}
	if !capCached {
		wg.Add(1)
		go func() {
			defer wg.Done()
			capToken, errCap = deps.Metadata.IdentityToken(ctx, capAudience)
			if errCap == nil {
				deps.TokenCache.Put(capAudience, capToken, now.Add(identityTokenCacheTTL))
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errTenant, errCap); err != nil {
		return "", "", false, err
	}
	return tenantToken, capToken, tenantCached || capCached, nil
}

func BrokerPost(ctx context.Context, deps BrokerClientDeps, path string, body map[string]any, opts ...BrokerPostOptions) (*http.Response, error) {
	var opt BrokerPostOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	capName := opt.Capability
	if capName == "" {
		capName = BrokerCapabilityCredential
	}
	spec, ok := brokerCapabilities[capName]
	if !ok {
		return nil, fmt.Errorf("unknown broker capability %q", capName)
	}

	payload := make(map[string]any, len(body)+1)
	for k, v := range body {
		payload[k] = v
	}
	payload["gatewayId"] = deps.GatewayID
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	timeout := deps.BrokerTimeout
	if timeout <= 0 {
		timeout = defaultBrokerTimeout
	}

	doRequest := func(bypassCache bool) (*http.Response, bool, error) {
		tenantToken, capToken, usedCache, err := fetchBrokerTokens(ctx, deps, spec.audience, bypassCache)
		if err != nil {
			return nil, false, err
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, deps.APIUrl+"/internal/fleet/"+path, bytes.NewReader(raw))
		if err != nil {
			cancel()
			return nil, false, err
		}
		for k, v := range opt.Headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-k8s-sa-token", tenantToken)
		req.Header.Set(spec.header, capToken)

		resp, err := deps.HTTPClient.Do(req)
		if err != nil {
			cancel()
			return nil, false, err
		}
		resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
		return resp, usedCache, nil
	}

	resp, usedCache, err := doRequest(false)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && usedCache && deps.TokenCache != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		deps.TokenCache.Invalidate(TenantTokenAudience, spec.audience)
		resp, _, err = doRequest(true)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func BrokerFailure(label string, resp *http.Response) error {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := truncateText(string(bodyBytes), 200)
	return fmt.Errorf("%s: HTTP %d %s", label, resp.StatusCode, text)
}
