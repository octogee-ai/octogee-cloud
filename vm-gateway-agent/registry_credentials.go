package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const SecretManagerAPI = "https://secretmanager.googleapis.com/v1"

type RegistryCredentialProvider struct {
	Provider string
	Secret   string
}

type RegistryCredentials map[string]RegistryCredentialProvider

var (
	googleRegistryHostRe = regexp.MustCompile(`^([a-z0-9-]+-docker\.pkg\.dev|([a-z]+\.)?gcr\.io)$`)
	registryHostRe       = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:\d+)?$`)
	secretVersionRe      = regexp.MustCompile(`^projects/[a-z0-9-]+/secrets/[A-Za-z0-9_-]+/versions/([1-9]\d*|latest)$`)
)

func parseCredentialEntry(host, provider, reference string) (RegistryCredentialProvider, error) {
	switch provider {
	case "google-identity":
		if !googleRegistryHostRe.MatchString(host) {
			return RegistryCredentialProvider{}, fmt.Errorf("google-identity applies only to Google registries, not %s", host)
		}
		if reference != "" {
			return RegistryCredentialProvider{}, fmt.Errorf("malformed entry for %s", host)
		}
		return RegistryCredentialProvider{Provider: "google-identity"}, nil
	case "anonymous":
		if reference != "" {
			return RegistryCredentialProvider{}, fmt.Errorf("malformed entry for %s", host)
		}
		return RegistryCredentialProvider{Provider: "anonymous"}, nil
	case "secret-ref":
		if reference == "" || !secretVersionRe.MatchString(reference) {
			return RegistryCredentialProvider{}, fmt.Errorf("malformed secret-ref for %s", host)
		}
		return RegistryCredentialProvider{Provider: "secret-ref", Secret: reference}, nil
	default:
		return RegistryCredentialProvider{}, fmt.Errorf("unknown provider '%s' for %s", provider, host)
	}
}

func ParseRegistryCredentials(text string) (RegistryCredentials, error) {
	credentials := make(RegistryCredentials)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		named := fields[0]
		var provider, secret string
		if len(fields) > 1 {
			provider = fields[1]
		}
		if len(fields) > 2 {
			secret = fields[2]
		}
		host := CanonicalRegistryHost(named)
		if !registryHostRe.MatchString(named) {
			return nil, fmt.Errorf("registry credentials: malformed registry host %s", named)
		}
		if len(fields) > 3 {
			return nil, fmt.Errorf("registry credentials: malformed entry for %s", host)
		}
		if _, exists := credentials[host]; exists {
			return nil, fmt.Errorf("registry credentials: %s is named twice", host)
		}
		entry, err := parseCredentialEntry(host, provider, secret)
		if err != nil {
			return nil, fmt.Errorf("registry credentials: %s", err.Error())
		}
		credentials[host] = entry
	}
	return credentials, nil
}

func RegistryProviderFor(credentials RegistryCredentials, host string) RegistryCredentialProvider {
	if entry, ok := credentials[host]; ok {
		return entry
	}
	if googleRegistryHostRe.MatchString(host) {
		return RegistryCredentialProvider{Provider: "google-identity"}
	}
	return RegistryCredentialProvider{Provider: "anonymous"}
}

type RegistryAuthDeps struct {
	Metadata            MetadataClient
	HTTPClient          HTTPDoer
	RegistryCredentials RegistryCredentials
	SecretManagerBase   string
}

func fetchSecretCredential(ctx context.Context, deps RegistryAuthDeps, host, secret, accessToken string) (string, string, error) {
	base := deps.SecretManagerBase
	if base == "" {
		base = SecretManagerAPI
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/"+secret+":access", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("authorization", "Bearer "+accessToken)
	resp, err := deps.HTTPClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "", "", fmt.Errorf("registry credential secret %s for %s was not found", secret, host)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("Secret Manager answered HTTP %d for %s (%s)", resp.StatusCode, secret, host)
	}
	var body struct {
		Payload *struct {
			Data any `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", "", err
	}
	if body.Payload == nil {
		return "", "", fmt.Errorf("secret %s for %s has no payload", secret, host)
	}
	b64, ok := body.Payload.Data.(string)
	if !ok {
		return "", "", fmt.Errorf("secret %s for %s has no payload", secret, host)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", "", err
	}
	credential := strings.TrimRight(string(decoded), "\r\n")
	colon := strings.IndexByte(credential, ':')
	if colon <= 0 || colon == len(credential)-1 {
		return "", "", fmt.Errorf("secret %s for %s must hold username:password", secret, host)
	}
	return credential[:colon], credential[colon+1:], nil
}

func CreateRegistryAuth(deps RegistryAuthDeps) func(ctx context.Context, imageRef string) (*string, error) {
	var (
		mu       sync.Mutex
		cached   string
		hasToken bool
	)
	getToken := func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if hasToken {
			return cached, nil
		}
		tok, err := deps.Metadata.AccessToken(ctx)
		if err != nil {
			return "", err
		}
		cached = tok
		hasToken = true
		return tok, nil
	}
	return func(ctx context.Context, imageRef string) (*string, error) {
		host := RegistryHostOf(imageRef)
		provider := RegistryProviderFor(deps.RegistryCredentials, host)
		switch provider.Provider {
		case "anonymous":
			return nil, nil
		case "google-identity":
			tok, err := getToken(ctx)
			if err != nil {
				return nil, err
			}
			hdr, err := RegistryAuthHeader(host, "oauth2accesstoken", tok)
			if err != nil {
				return nil, err
			}
			return &hdr, nil
		case "secret-ref":
			tok, err := getToken(ctx)
			if err != nil {
				return nil, err
			}
			user, pass, err := fetchSecretCredential(ctx, deps, host, provider.Secret, tok)
			if err != nil {
				return nil, err
			}
			hdr, err := RegistryAuthHeader(host, user, pass)
			if err != nil {
				return nil, err
			}
			return &hdr, nil
		default:
			return nil, fmt.Errorf("unknown registry provider %q", provider.Provider)
		}
	}
}
