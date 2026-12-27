package kube

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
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
	return fmt.Sprintf("gateway-auth-token-%s", gatewayID)
}

func DefaultGatewayAuthTokenKey() string {
	return "token"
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

func DefaultGatewayTurnCapabilitySecretName(gatewayID string) string {
	return "gateway-turn-capability-" + gatewayID
}

func encodeTurnKeyPairPEM(pub ed25519.PublicKey, priv ed25519.PrivateKey) (pubPEM, privPEM string, err error) {
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	privBlock := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	pubBlock := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	return string(pubBlock), string(privBlock), nil
}

func parseExistingTurnCapabilitySecret(obj map[string]any) (pubPEM, kid string, ok bool) {
	data, _ := obj["data"].(map[string]any)
	encPriv, _ := data["private-key"].(string)
	if encPriv == "" {
		return "", "", false
	}
	rawPriv, err := base64.StdEncoding.DecodeString(encPriv)
	if err != nil {
		return "", "", false
	}
	priv, err := turncap.ParsePrivateKeyPEM(string(rawPriv))
	if err != nil {
		return "", "", false
	}
	pub, isEd := priv.Public().(ed25519.PublicKey)
	if !isEd {
		return "", "", false
	}
	derivedPubPEM, _, err := encodeTurnKeyPairPEM(pub, priv)
	if err != nil {
		return "", "", false
	}
	return derivedPubPEM, turncap.KeyIDFromPublicKey(pub), true
}

// EnsureGatewayTurnCapabilitySecretNamed idempotently ensures an Ed25519
// signing keypair in secretName (falling back to the default per-gateway secret
// name when empty) for gatewayID inside namespace so gateways never share a
// global signing key.
func (e *AuthSecretEnsurer) EnsureGatewayTurnCapabilitySecretNamed(ctx context.Context, namespace, gatewayID, secretName string) (pubPEM, kid string, err error) {
	if e == nil || e.Client == nil {
		return "", "", errors.New("auth secret ensurer client is nil")
	}
	gatewayID = strings.TrimSpace(gatewayID)
	if gatewayID == "" {
		return "", "", errors.New("gatewayID is required")
	}
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		secretName = DefaultGatewayTurnCapabilitySecretName(gatewayID)
	}
	obj, found, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil {
		return "", "", err
	}
	if found {
		if pub, k, ok := parseExistingTurnCapabilitySecret(obj); ok {
			return pub, k, nil
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	pubPEM, privPEM, err := encodeTurnKeyPairPEM(pub, priv)
	if err != nil {
		return "", "", err
	}
	kid = turncap.KeyIDFromPublicKey(pub)
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": namespace,
			"labels": map[string]string{
				"app.kubernetes.io/part-of":    "octogee-gateway",
				"app.kubernetes.io/managed-by": "glm-controller",
				"octogee.io/gateway-id":        gatewayID,
			},
		},
		"type": "Opaque",
		"data": map[string]string{
			"private-key": base64.StdEncoding.EncodeToString([]byte(privPEM)),
			"public-key":  base64.StdEncoding.EncodeToString([]byte(pubPEM)),
			"kid":         base64.StdEncoding.EncodeToString([]byte(kid)),
		},
	}
	path, err := ResourcePath("v1", "Secret", namespace, "")
	if err != nil {
		return "", "", err
	}
	if err := e.Client.Create(ctx, path, manifest, nil); err != nil {
		if IsAlreadyExistsError(err) || IsConflictError(err) {
			existing, exFound, readErr := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
			if readErr == nil && exFound {
				if p, k, ok := parseExistingTurnCapabilitySecret(existing); ok {
					return p, k, nil
				}
			}
		}
		return "", "", err
	}
	return pubPEM, kid, nil
}

// EnsureGatewayTurnCapabilitySecret idempotently provisions a unique Ed25519
// signing keypair for gatewayID inside namespace using the default per-gateway
// secret name.
func (e *AuthSecretEnsurer) EnsureGatewayTurnCapabilitySecret(ctx context.Context, namespace, gatewayID string) (pubPEM, kid string, err error) {
	return e.EnsureGatewayTurnCapabilitySecretNamed(ctx, namespace, gatewayID, "")
}

type ServiceAccountEnsurer struct {
	Client *Client
}

type sharedGatewaySecretSpec struct {
	name     string
	key      string
	optional bool
}

var sharedGatewaySecretSpecs = []sharedGatewaySecretSpec{
	{name: "octogee-fleet-controller", key: "public-key", optional: false},
	{name: "agent-control-router", key: "public-key", optional: false},
	{name: "byot-sync-internal", key: "public-key", optional: false},
}

// SharedGatewaySecretsEnsurer projects only gateway-safe secret keys from the
// control-plane namespace into an isolated gateway namespace. Private signing
// keys held by control-plane services (octogee-fleet-controller/private-key,
// agent-control-router/secret, byot-sync-internal/secret) are never copied.
type SharedGatewaySecretsEnsurer struct {
	Client *Client
}

func (e *SharedGatewaySecretsEnsurer) deleteManagedGatewaySecret(ctx context.Context, gatewayNS, name string) error {
	dst, dstFound, err := e.Client.GetResource(ctx, "v1", "Secret", gatewayNS, name)
	if err != nil || !dstFound {
		return err
	}
	dstMeta, _ := dst["metadata"].(map[string]any)
	dstLabels, _ := dstMeta["labels"].(map[string]any)
	if dstLabels["app.kubernetes.io/managed-by"] != "glm-controller" {
		return nil
	}
	path, err := ResourcePath("v1", "Secret", gatewayNS, name)
	if err != nil {
		return err
	}
	if _, err := e.Client.Delete(ctx, path, nil); err != nil {
		return fmt.Errorf("delete stale projected secret %s/%s: %w", gatewayNS, name, err)
	}
	return nil
}

func (e *SharedGatewaySecretsEnsurer) syncSharedGatewaySecret(ctx context.Context, controlPlaneNS, gatewayNS string, spec sharedGatewaySecretSpec) error {
	src, found, err := e.Client.GetResource(ctx, "v1", "Secret", controlPlaneNS, spec.name)
	if err != nil {
		return fmt.Errorf("read control-plane secret %s/%s: %w", controlPlaneNS, spec.name, err)
	}
	var encoded string
	if found {
		data, _ := src["data"].(map[string]any)
		encoded, _ = data[spec.key].(string)
	}
	if !found || encoded == "" {
		if spec.optional {
			return e.deleteManagedGatewaySecret(ctx, gatewayNS, spec.name)
		}
		if !found {
			return fmt.Errorf("control-plane secret %s/%s not found", controlPlaneNS, spec.name)
		}
		return fmt.Errorf("control-plane secret %s/%s missing key %q", controlPlaneNS, spec.name, spec.key)
	}
	path, err := ResourcePath("v1", "Secret", gatewayNS, spec.name)
	if err != nil {
		return err
	}
	const maxConflictAttempts = 3
	for attempt := 0; attempt < maxConflictAttempts; attempt++ {
		dst, dstFound, err := e.Client.GetResource(ctx, "v1", "Secret", gatewayNS, spec.name)
		if err != nil {
			return fmt.Errorf("read gateway secret %s/%s: %w", gatewayNS, spec.name, err)
		}
		var resourceVersion string
		if dstFound {
			dstData, _ := dst["data"].(map[string]any)
			dstMeta, _ := dst["metadata"].(map[string]any)
			dstLabels, _ := dstMeta["labels"].(map[string]any)
			if len(dstData) == 1 &&
				dstData[spec.key] == encoded &&
				dstLabels["app.kubernetes.io/managed-by"] == "glm-controller" &&
				dstLabels["app.kubernetes.io/part-of"] == "octogee-gateway" {
				return nil
			}
			resourceVersion, _ = dstMeta["resourceVersion"].(string)
		}
		meta := map[string]any{
			"name":      spec.name,
			"namespace": gatewayNS,
			"labels": map[string]string{
				"app.kubernetes.io/managed-by": "glm-controller",
				"app.kubernetes.io/part-of":    "octogee-gateway",
			},
		}
		if dstFound && resourceVersion != "" {
			meta["resourceVersion"] = resourceVersion
		}
		manifest := map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"type":       "Opaque",
			"metadata":   meta,
			"data": map[string]string{
				spec.key: encoded,
			},
		}
		if dstFound {
			// Intentionally take over and replace any pre-existing secret of this reserved
			// name in the isolated gateway namespace so extra keys (e.g. a manually copied
			// private signing key) are guaranteed stripped.
			err = e.Client.Replace(ctx, path, manifest, nil)
			if err == nil {
				return nil
			}
			if IsConflictError(err) && attempt+1 < maxConflictAttempts {
				continue
			}
			return fmt.Errorf("replace projected secret %s/%s: %w", gatewayNS, spec.name, err)
		}
		err = e.Client.ServerSideApply(ctx, path, manifest, DefaultHelmFieldManager, true, nil)
		if err == nil {
			return nil
		}
		if IsConflictError(err) && attempt+1 < maxConflictAttempts {
			continue
		}
		return fmt.Errorf("project secret %s/%s: %w", gatewayNS, spec.name, err)
	}
	return nil
}

func (e *SharedGatewaySecretsEnsurer) EnsureSharedGatewaySecrets(ctx context.Context, controlPlaneNS, gatewayNS string) error {
	if e == nil || e.Client == nil {
		return nil
	}
	controlPlaneNS = strings.TrimSpace(controlPlaneNS)
	gatewayNS = strings.TrimSpace(gatewayNS)
	if controlPlaneNS == "" || gatewayNS == "" || controlPlaneNS == gatewayNS {
		return nil
	}
	var errs []error
	for _, spec := range sharedGatewaySecretSpecs {
		if err := e.syncSharedGatewaySecret(ctx, controlPlaneNS, gatewayNS, spec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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

type ModelKeySource interface {
	ReadSecretWithLabels(context.Context, string, string) (string, map[string]string, error)
	WriteSecret(context.Context, secretstore.SecretWrite) (string, error)
	DeleteSecret(context.Context, string) (bool, error)
}

type ModelKeySecretEnsurer struct {
	Client                      *Client
	Source                      ModelKeySource
	IssueURL, RevokeURL, Bearer string
	HTTP                        *http.Client
}

func DefaultModelKeySecretName(gatewayID string) string {
	return fmt.Sprintf("gateway-model-key-%s", gatewayID)
}

func (e *ModelKeySecretEnsurer) exchange(ctx context.Context, id, owner string, revoke bool) (string, error) {
	url := e.IssueURL
	if revoke {
		url = e.RevokeURL
	}
	if url == "" {
		return "", nil
	}
	if e.HTTP == nil || e.Bearer == "" {
		return "", errors.New("model issuer unavailable")
	}
	body := map[string]string{"gatewayId": id, "secretName": DefaultModelKeySecretName(id), "provider": "anthropic"}
	if owner != "" {
		body["ownerUid"] = owner
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return "", errors.New("invalid model issuer endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+e.Bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return "", errors.New("model issuer unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("model issuer returned HTTP %d", resp.StatusCode)
	}
	if revoke || resp.StatusCode == http.StatusNoContent {
		return "", nil
	}
	var result struct {
		Value, APIKey, Provider string
		Capped                  bool
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", errors.New("invalid model issuer response")
	}
	if result.Value == "" {
		result.Value = result.APIKey
	}
	if result.Value == "" {
		return "", nil
	}
	if result.Provider != "anthropic" || !result.Capped || strings.TrimSpace(result.Value) == "" {
		return "", errors.New("model issuer did not confirm a capped provider grant")
	}
	return strings.TrimSpace(result.Value), nil
}

func (e *ModelKeySecretEnsurer) Sync(ctx context.Context, namespace, id, owner string, eligible bool, check func() error) (bool, error) {
	if e == nil || e.Client == nil || e.Source == nil || check == nil || namespace == "" || id == "" {
		return false, errors.New("model issuer needs gateway custody")
	}
	name := DefaultModelKeySecretName(id)
	value, labels, err := e.Source.ReadSecretWithLabels(ctx, name, "latest")
	missing := secretstore.IsSecretNotFound(err)
	if err != nil && !missing {
		return false, errors.New("model source unavailable")
	}
	expected := map[string]string{"octogee_kind": "gateway_model_key", "gateway_id": id, "provider": "anthropic", "capped": "true"}
	if !eligible && !missing {
		if err := check(); err != nil {
			return false, err
		}
		if _, err := e.exchange(ctx, id, owner, true); err != nil {
			return false, err
		}
		if err := check(); err != nil {
			return false, err
		}
		if _, err := e.Source.DeleteSecret(ctx, name); err != nil {
			return false, errors.New("model source retirement failed")
		}
	} else if eligible && missing && e.IssueURL != "" {
		if err := check(); err != nil {
			return false, err
		}
		value, err = e.exchange(ctx, id, owner, false)
		if err != nil {
			return false, err
		}
		if value != "" {
			if err := check(); err != nil {
				return false, err
			}
			if _, err := e.Source.WriteSecret(ctx, secretstore.SecretWrite{Name: name, Value: value, Labels: expected}); err != nil {
				return false, errors.New("model source publication failed")
			}
			value, labels, err = e.Source.ReadSecretWithLabels(ctx, name, "latest")
			if err != nil {
				return false, errors.New("model source verification failed")
			}
		}
	}
	valid := eligible && strings.TrimSpace(value) != ""
	for k, v := range expected {
		valid = valid && labels[k] == v
	}
	live, found, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, name)
	if err != nil {
		return false, errors.New("gateway model projection unavailable")
	}
	if !valid {
		if !found {
			return false, nil
		}
		if err := check(); err != nil {
			return false, err
		}
		if err := e.Client.DeleteObservedResource(ctx, "Secret", namespace, name); err != nil {
			return false, errors.New("gateway model projection retirement failed")
		}
		return true, nil
	}
	meta := map[string]any{"name": name, "namespace": namespace}
	liveMeta, _ := live["metadata"].(map[string]any)
	encoded := base64.StdEncoding.EncodeToString([]byte(strings.TrimSpace(value)))
	const field = "anthropic_api_key"
	data, _ := live["data"].(map[string]any)
	same := found && data[field] == encoded
	for k, want := range map[string]map[string]string{
		"labels":      {"app.kubernetes.io/managed-by": "glm-controller", "octogee.ai/secret-kind": "gateway-model-key", "octogee.ai/gateway-id": id, "octogee.ai/provider": "anthropic"},
		"annotations": {"octogee.ai/source-secret": name, "octogee.ai/source-contract": "Secret Manager labels octogee_kind=gateway_model_key,gateway_id=<gateway>,provider=anthropic,capped=true"},
	} {
		meta[k] = want
		have, _ := liveMeta[k].(map[string]any)
		for key, v := range want {
			same = same && have[key] == v
		}
	}
	if same {
		return false, nil
	}
	if found {
		meta["resourceVersion"] = liveMeta["resourceVersion"]
	}
	if err := check(); err != nil {
		return false, err
	}
	path, err := ResourcePath("v1", "Secret", namespace, name)
	if err != nil {
		return false, err
	}
	obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "metadata": meta, "data": map[string]string{field: encoded}}
	if err := e.Client.ServerSideApply(ctx, path, obj, DefaultHelmFieldManager, true, nil); err != nil {
		return false, errors.New("gateway model projection failed")
	}
	return true, nil
}
