package kube

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"
)

const WorkloadIdentityAnnotation = "iam.gke.io/gcp-service-account"

type GatewayServiceAccountSpec struct {
	Create      bool              `json:"create,omitempty"`
	Name        string            `json:"name,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

func WithoutGatewayWorkloadIdentity(sa *GatewayServiceAccountSpec) *GatewayServiceAccountSpec {
	if sa == nil {
		return nil
	}
	if len(sa.Annotations) == 0 {
		return sa
	}
	if _, hasWI := sa.Annotations[WorkloadIdentityAnnotation]; !hasWI {
		return sa
	}
	nextAnnotations := make(map[string]string, len(sa.Annotations))
	for k, v := range sa.Annotations {
		if k != WorkloadIdentityAnnotation {
			nextAnnotations[k] = v
		}
	}
	if len(nextAnnotations) == 0 {
		nextAnnotations = nil
	}
	return &GatewayServiceAccountSpec{
		Create:      sa.Create,
		Name:        sa.Name,
		Annotations: nextAnnotations,
	}
}

type AuthSecretEnsurer struct {
	Client       *Client
	RandTokenGen func() (string, error)
}

func DefaultGatewayAuthSecretName(gatewayID string) string {
	return fmt.Sprintf("octogee-gateway-%s-auth", gatewayID)
}

func DefaultGatewayAuthTokenKey() string {
	return "OPENCLAW_GATEWAY_TOKEN"
}

func generateRandomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (e *AuthSecretEnsurer) ReadGatewayAuthSecret(ctx context.Context, namespace, secretName string) (string, bool, error) {
	if e == nil || e.Client == nil {
		return "", false, errors.New("auth secret ensurer client is nil")
	}
	obj, ok, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil || !ok {
		return "", ok, err
	}
	data, _ := obj["data"].(map[string]any)
	encoded, _ := data[DefaultGatewayAuthTokenKey()].(string)
	if encoded == "" {
		return "", true, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", true, fmt.Errorf("decode auth secret token: %w", err)
	}
	return string(raw), true, nil
}

func (e *AuthSecretEnsurer) EnsureGatewayAuthSecret(ctx context.Context, namespace, gatewayID, secretName, key string) (string, error) {
	if e == nil || e.Client == nil {
		return "", errors.New("auth secret ensurer client is nil")
	}
	if secretName == "" {
		secretName = DefaultGatewayAuthSecretName(gatewayID)
	}
	if key == "" {
		key = DefaultGatewayAuthTokenKey()
	}
	obj, ok, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil {
		return "", err
	}
	if ok {
		data, _ := obj["data"].(map[string]any)
		if encoded, _ := data[key].(string); encoded != "" {
			if decoded, decErr := base64.StdEncoding.DecodeString(encoded); decErr == nil && len(decoded) > 0 {
				return string(decoded), nil
			}
		}
	}
	gen := e.RandTokenGen
	if gen == nil {
		gen = generateRandomToken
	}
	token, err := gen()
	if err != nil {
		return "", err
	}
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": namespace,
			"labels": map[string]string{
				"app.kubernetes.io/part-of": "octogee-gateway",
				"octogee.io/gateway-id":     gatewayID,
			},
		},
		"type": "Opaque",
		"data": map[string]string{
			key: base64.StdEncoding.EncodeToString([]byte(token)),
		},
	}
	path, err := ResourcePath("v1", "Secret", namespace, "")
	if err != nil {
		return "", err
	}
	if err := e.Client.Create(ctx, path, manifest, nil); err != nil {
		if IsAlreadyExistsError(err) || IsConflictError(err) {
			existing, found, readErr := e.ReadGatewayAuthSecret(ctx, namespace, secretName)
			if readErr == nil && found && existing != "" {
				return existing, nil
			}
		}
		return "", err
	}
	return token, nil
}

type ServiceAccountEnsurer struct {
	Client *Client
}

func (e *ServiceAccountEnsurer) EnsureGatewayServiceAccount(ctx context.Context, namespace, gatewayID string, spec *GatewayServiceAccountSpec) (string, error) {
	if e == nil || e.Client == nil {
		return "", errors.New("service account ensurer client is nil")
	}
	if spec == nil {
		return "", nil
	}
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = fmt.Sprintf("octogee-gateway-%s", gatewayID)
	}
	if !spec.Create {
		return name, nil
	}
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "ServiceAccount",
		"metadata": map[string]any{
			"name":        name,
			"namespace":   namespace,
			"annotations": maps.Clone(spec.Annotations),
			"labels": map[string]string{
				"app.kubernetes.io/part-of": "octogee-gateway",
				"octogee.io/gateway-id":     gatewayID,
			},
		},
	}
	path, err := ResourcePath("v1", "ServiceAccount", namespace, name)
	if err != nil {
		return "", err
	}
	if err := e.Client.ServerSideApply(ctx, path, manifest, DefaultHelmFieldManager, true, nil); err != nil {
		return "", err
	}
	return name, nil
}

type ModelKeySourceResult struct {
	Mode      string            `json:"mode"`
	Data      map[string]string `json:"data"`
	ExpiresAt *int64            `json:"expiresAt,omitempty"`
}

type ModelKeySourceIssuer interface {
	Issue(ctx context.Context, gatewayID, authToken, reason string) (*ModelKeySourceResult, error)
}

type HTTPModelKeySourceIssuer struct {
	BaseURL        string
	GatewayAuthKey string
	Transport      http.RoundTripper
	Now            func() time.Time
}

func (i *HTTPModelKeySourceIssuer) Issue(ctx context.Context, gatewayID, authToken, reason string) (*ModelKeySourceResult, error) {
	if i == nil || i.BaseURL == "" {
		return nil, errors.New("model key issuer base URL is not configured")
	}
	endpoint := strings.TrimRight(i.BaseURL, "/") + "/api/internal/fleet/model-key-source"
	payload, _ := json.Marshal(map[string]any{
		"gatewayId": gatewayID,
		"reason":    reason,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(payload)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if authToken != "" {
		req.Header.Set("Authorization", "Bearer "+authToken)
	}
	if i.GatewayAuthKey != "" {
		req.Header.Set("X-Internal-Service-Key", i.GatewayAuthKey)
	}
	client := &http.Client{Transport: i.Transport, Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("model key issuer returned HTTP %d", resp.StatusCode)
	}
	var res ModelKeySourceResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, err
	}
	return &res, nil
}

type ModelKeySecretEnsurer struct {
	Client *Client
	Issuer ModelKeySourceIssuer
	Now    func() time.Time
}

func DefaultModelKeySecretName(gatewayID string) string {
	return fmt.Sprintf("octogee-gateway-%s-model-keys", gatewayID)
}

func (e *ModelKeySecretEnsurer) EnsureModelKeySecret(ctx context.Context, namespace, gatewayID, secretName, authToken, reason string, forceRefresh bool) (string, error) {
	if e == nil || e.Client == nil {
		return "", errors.New("model key secret ensurer client is nil")
	}
	if secretName == "" {
		secretName = DefaultModelKeySecretName(gatewayID)
	}
	if !forceRefresh {
		if existing, ok, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName); err != nil {
			return "", err
		} else if ok {
			meta, _ := existing["metadata"].(map[string]any)
			anns, _ := meta["annotations"].(map[string]any)
			expStr, _ := anns["octogee.io/expires-at"].(string)
			if expStr == "" {
				return secretName, nil
			}
			if expMs, convErr := parseInt64String(expStr); convErr == nil {
				nowMs := time.Now().UnixMilli()
				if e.Now != nil {
					nowMs = e.Now().UnixMilli()
				}
				if expMs > nowMs+60_000 {
					return secretName, nil
				}
			}
		}
	}
	if e.Issuer == nil {
		return "", errors.New("model key source issuer is required")
	}
	issued, err := e.Issuer.Issue(ctx, gatewayID, authToken, reason)
	if err != nil {
		return "", err
	}
	encodedData := make(map[string]string, len(issued.Data))
	for k, v := range issued.Data {
		encodedData[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	anns := map[string]string{
		"octogee.io/model-key-mode": issued.Mode,
		"octogee.io/digest":         digestStringMap(issued.Data),
	}
	if issued.ExpiresAt != nil {
		anns["octogee.io/expires-at"] = fmt.Sprintf("%d", *issued.ExpiresAt)
	}
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":        secretName,
			"namespace":   namespace,
			"annotations": anns,
			"labels": map[string]string{
				"app.kubernetes.io/part-of": "octogee-gateway",
				"octogee.io/gateway-id":     gatewayID,
			},
		},
		"type": "Opaque",
		"data": encodedData,
	}
	path, err := ResourcePath("v1", "Secret", namespace, secretName)
	if err != nil {
		return "", err
	}
	if err := e.Client.ServerSideApply(ctx, path, manifest, DefaultHelmFieldManager, true, nil); err != nil {
		return "", err
	}
	return secretName, nil
}

func digestStringMap(m map[string]string) string {
	b, _ := json.Marshal(m)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func parseInt64String(raw string) (int64, error) {
	var out int64
	_, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &out)
	return out, err
}
