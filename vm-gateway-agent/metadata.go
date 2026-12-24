package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	MetadataBase             = "http://169.254.169.254/computeMetadata/v1"
	PreemptionWaitTimeoutSec = 300
	defaultMetadataTimeout   = 5 * time.Second
)

var AccessTokenScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
}

type InstanceIdentity struct {
	InstanceID   string `json:"instanceId"`
	InstanceName string `json:"instanceName"`
	Zone         string `json:"zone"`
}

type MetadataClient interface {
	IdentityToken(ctx context.Context, audience string) (string, error)
	AccessToken(ctx context.Context) (string, error)
	InstanceIdentity(ctx context.Context) (InstanceIdentity, error)
	Attribute(ctx context.Context, key string) (*string, error)
	Preempted(ctx context.Context, waitForChange bool) (bool, error)
}

type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type httpMetadataClient struct {
	client  HTTPDoer
	baseURL string
	timeout time.Duration
}

var defaultMetadataHTTPClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport}
}()

func CreateMetadataClient(doer ...HTTPDoer) MetadataClient {
	var c HTTPDoer = defaultMetadataHTTPClient
	if len(doer) > 0 && doer[0] != nil {
		c = doer[0]
	}
	return &httpMetadataClient{
		client:  c,
		baseURL: MetadataBase,
		timeout: defaultMetadataTimeout,
	}
}

func (m *httpMetadataClient) get(ctx context.Context, path string, timeout time.Duration) (*http.Response, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, m.baseURL+"/"+path, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := m.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (m *httpMetadataClient) text(ctx context.Context, path string) (string, error) {
	resp, err := m.get(ctx, path, m.timeout)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("metadata %s: HTTP %d", path, resp.StatusCode)
	}
	return strings.TrimSpace(string(body)), nil
}

func (m *httpMetadataClient) IdentityToken(ctx context.Context, audience string) (string, error) {
	return m.text(ctx, "instance/service-accounts/default/identity?audience="+url.QueryEscape(audience)+"&format=full")
}

func (m *httpMetadataClient) AccessToken(ctx context.Context) (string, error) {
	path := "instance/service-accounts/default/token?scopes=" + url.QueryEscape(strings.Join(AccessTokenScopes, ","))
	resp, err := m.get(ctx, path, m.timeout)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("metadata access token: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var payload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	if payload.AccessToken == "" {
		return "", errors.New("metadata access token: empty response")
	}
	return payload.AccessToken, nil
}

func (m *httpMetadataClient) InstanceIdentity(ctx context.Context) (InstanceIdentity, error) {
	var (
		id, name, zonePath      string
		errID, errName, errZone error
		wg                      sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); id, errID = m.text(ctx, "instance/id") }()
	go func() { defer wg.Done(); name, errName = m.text(ctx, "instance/name") }()
	go func() { defer wg.Done(); zonePath, errZone = m.text(ctx, "instance/zone") }()
	wg.Wait()
	if err := errors.Join(errID, errName, errZone); err != nil {
		return InstanceIdentity{}, err
	}
	parts := strings.Split(zonePath, "/")
	zone := parts[len(parts)-1]
	return InstanceIdentity{InstanceID: id, InstanceName: name, Zone: zone}, nil
}

func (m *httpMetadataClient) Attribute(ctx context.Context, key string) (*string, error) {
	resp, err := m.get(ctx, "instance/attributes/"+url.PathEscape(key), m.timeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("metadata attribute %s: HTTP %d", key, resp.StatusCode)
	}
	val := strings.TrimSpace(string(raw))
	return &val, nil
}

func (m *httpMetadataClient) Preempted(ctx context.Context, waitForChange bool) (bool, error) {
	var (
		resp *http.Response
		err  error
	)
	if waitForChange {
		path := fmt.Sprintf("instance/preempted?wait_for_change=true&timeout_sec=%d", PreemptionWaitTimeoutSec)
		resp, err = m.get(ctx, path, time.Duration(PreemptionWaitTimeoutSec+10)*time.Second)
	} else {
		resp, err = m.get(ctx, "instance/preempted", m.timeout)
	}
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("metadata instance/preempted: HTTP %d", resp.StatusCode)
	}
	return strings.TrimSpace(string(raw)) == "TRUE", nil
}
