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

type BrokerClientDeps struct {
	GatewayID     string
	APIUrl        string
	Metadata      MetadataClient
	HTTPClient    HTTPDoer
	BrokerTimeout time.Duration
}

type BrokerPostOptions struct {
	Headers    map[string]string
	Capability BrokerCapability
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

	var (
		tenantToken, capToken string
		errTenant, errCap     error
		wg                    sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		tenantToken, errTenant = deps.Metadata.IdentityToken(ctx, TenantTokenAudience)
	}()
	go func() { defer wg.Done(); capToken, errCap = deps.Metadata.IdentityToken(ctx, spec.audience) }()
	wg.Wait()
	if err := errors.Join(errTenant, errCap); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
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
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, deps.APIUrl+"/internal/fleet/"+path, bytes.NewReader(raw))
	if err != nil {
		cancel()
		return nil, err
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
		return nil, err
	}
	resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func BrokerFailure(label string, resp *http.Response) error {
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := string(bodyBytes)
	if len(text) > 200 {
		text = text[:200]
	}
	return fmt.Errorf("%s: HTTP %d %s", label, resp.StatusCode, text)
}
