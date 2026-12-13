package fleetbroker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

type SubscriptionCredential struct {
	Provider   string `json:"provider"`
	SecretName string `json:"secretName"`
	Credential string `json:"credential"`
}

// FetchSubscriptionCredentials distinguishes an explicitly empty integration
// from an unavailable broker. A routing failure must never remove profiles.
func (c *Client) FetchSubscriptionCredentials(ctx context.Context, agentID string) ([]SubscriptionCredential, error) {
	body, err := json.Marshal(map[string]string{"agentId": agentID})
	if err != nil {
		return nil, err
	}
	resp, err := InternalFetch(ctx, FetchOptions{
		Method: http.MethodPost, URL: byokBrokerBaseURL(c.lookupEnv) + "/internal/byok/byosub-cred",
		Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
		LookupEnv: c.lookupEnv, HTTPClient: c.httpClient, DisallowRedirects: true,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var payload struct {
		Error       string                   `json:"error"`
		Credentials []SubscriptionCredential `json:"credentials"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024+1))
	if err != nil || len(data) > 512*1024 || json.Unmarshal(data, &payload) != nil {
		return nil, errors.New("invalid subscription broker response")
	}
	if resp.StatusCode == http.StatusNotFound && payload.Error == "not_found" {
		return []SubscriptionCredential{}, nil
	}
	if resp.StatusCode != http.StatusOK || len(payload.Credentials) == 0 || len(payload.Credentials) > 3 {
		return nil, errors.New("subscription credential lookup failed")
	}
	return payload.Credentials, nil
}
