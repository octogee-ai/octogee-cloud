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

// AuthSecretResult describes an ensured per-gateway auth token Secret,
// including whether this call created it and the object's Kubernetes identity
// for safe conditional cleanup.
type AuthSecretResult struct {
	Token                    string
	Created                  bool
	ProvisioningUnregistered bool
	UID                      string
	ResourceVersion          string
}

func objectDeletionTimestamp(obj map[string]any) string {
	meta, _ := obj["metadata"].(map[string]any)
	ts, _ := meta["deletionTimestamp"].(string)
	return strings.TrimSpace(ts)
}

func objectAnnotation(obj map[string]any, key string) string {
	meta, _ := obj["metadata"].(map[string]any)
	anns, _ := meta["annotations"].(map[string]any)
	v, _ := anns[key].(string)
	return strings.TrimSpace(v)
}

func isProvisioningUnregistered(obj map[string]any) bool {
	return objectAnnotation(obj, ProvisioningUnregisteredAnnotKey) == "true"
}

func (e *AuthSecretEnsurer) ReadGatewayAuthSecretResult(ctx context.Context, namespace, secretName, key string) (AuthSecretResult, bool, error) {
	if e == nil || e.Client == nil {
		return AuthSecretResult{}, false, errors.New("auth secret ensurer client is nil")
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	if key == "" {
		key = DefaultGatewayAuthTokenKey()
	}
	obj, ok, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil || !ok {
		return AuthSecretResult{}, ok, err
	}
	if delTS := objectDeletionTimestamp(obj); delTS != "" {
		return AuthSecretResult{}, true, fmt.Errorf("auth secret %s/%s is terminating (deletionTimestamp=%s)", namespace, secretName, delTS)
	}
	data, _ := obj["data"].(map[string]any)
	encoded, _ := data[key].(string)
	token := ""
	if encoded != "" {
		raw, decErr := base64.StdEncoding.DecodeString(encoded)
		if decErr != nil {
			return AuthSecretResult{}, true, fmt.Errorf("decode auth secret token: %w", decErr)
		}
		token = string(raw)
	}
	uid, rv := objectIdentity(obj)
	return AuthSecretResult{
		Token:                    token,
		Created:                  false,
		ProvisioningUnregistered: isProvisioningUnregistered(obj),
		UID:                      uid,
		ResourceVersion:          rv,
	}, true, nil
}

func (e *AuthSecretEnsurer) EnsureGatewayAuthSecretWithResult(ctx context.Context, namespace, gatewayID, secretName, key string) (AuthSecretResult, error) {
	if e == nil || e.Client == nil {
		return AuthSecretResult{}, errors.New("auth secret ensurer client is nil")
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	if secretName == "" {
		secretName = DefaultGatewayAuthSecretName(gatewayID)
	}
	if key == "" {
		key = DefaultGatewayAuthTokenKey()
	}
	obj, ok, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil {
		return AuthSecretResult{}, err
	}
	if ok {
		if delTS := objectDeletionTimestamp(obj); delTS != "" {
			return AuthSecretResult{}, fmt.Errorf("auth secret %s/%s is terminating (deletionTimestamp=%s)", namespace, secretName, delTS)
		}
		data, _ := obj["data"].(map[string]any)
		if encoded, _ := data[key].(string); encoded != "" {
			if decoded, decErr := base64.StdEncoding.DecodeString(encoded); decErr == nil && len(decoded) > 0 {
				uid, rv := objectIdentity(obj)
				return AuthSecretResult{
					Token:                    string(decoded),
					Created:                  false,
					ProvisioningUnregistered: isProvisioningUnregistered(obj),
					UID:                      uid,
					ResourceVersion:          rv,
				}, nil
			}
		}
	}
	gen := e.RandTokenGen
	if gen == nil {
		gen = generateRandomToken
	}
	token, err := gen()
	if err != nil {
		return AuthSecretResult{}, err
	}
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": namespace,
			"labels": map[string]string{
				"app.kubernetes.io/part-of": "octogee-gateway",
				gatewayIDLabelKey:           gatewayID,
			},
			"annotations": map[string]string{
				ProvisioningUnregisteredAnnotKey: "true",
			},
		},
		"type": "Opaque",
		"data": map[string]string{
			key: base64.StdEncoding.EncodeToString([]byte(token)),
		},
	}
	path, err := ResourcePath("v1", "Secret", namespace, "")
	if err != nil {
		return AuthSecretResult{}, err
	}
	var createdObj map[string]any
	if err := e.Client.Create(ctx, path, manifest, &createdObj); err != nil {
		if IsAlreadyExistsError(err) || IsConflictError(err) {
			existing, found, readErr := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
			if readErr != nil {
				return AuthSecretResult{}, readErr
			}
			if !found {
				return AuthSecretResult{}, err
			}
			if delTS := objectDeletionTimestamp(existing); delTS != "" {
				return AuthSecretResult{}, fmt.Errorf("auth secret %s/%s is terminating (deletionTimestamp=%s)", namespace, secretName, delTS)
			}
			data, _ := existing["data"].(map[string]any)
			if encoded, _ := data[key].(string); encoded != "" {
				if decoded, decErr := base64.StdEncoding.DecodeString(encoded); decErr == nil && len(decoded) > 0 {
					uid, rv := objectIdentity(existing)
					return AuthSecretResult{
						Token:                    string(decoded),
						Created:                  false,
						ProvisioningUnregistered: isProvisioningUnregistered(existing),
						UID:                      uid,
						ResourceVersion:          rv,
					}, nil
				}
			}
		}
		return AuthSecretResult{}, err
	}
	uid, rv := objectIdentity(createdObj)
	return AuthSecretResult{
		Token:                    token,
		Created:                  true,
		ProvisioningUnregistered: true,
		UID:                      uid,
		ResourceVersion:          rv,
	}, nil
}

func (e *AuthSecretEnsurer) EnsureGatewayAuthSecret(ctx context.Context, namespace, gatewayID, secretName, key string) (string, error) {
	res, err := e.EnsureGatewayAuthSecretWithResult(ctx, namespace, gatewayID, secretName, key)
	if err != nil {
		return "", err
	}
	return res.Token, nil
}

const (
	gatewayIDLabelKey                   = "octogee.io/gateway-id"
	gatewaySecretRoleLabelKey           = "octogee.io/secret-role"
	turnCapabilitySecretRole            = "turn-capability"
	ProvisioningUnregisteredAnnotKey    = "octogee.ai/provisioning-unregistered"
	ProvisioningAdoptedRevisionAnnotKey = "octogee.ai/provisioning-adopted-revision"
	ProvisioningCommittedNonceAnnotKey  = "octogee.ai/provisioning-committed-nonce"
	LegacyGlobalTurnCapSecretName       = "gateway-turn-capability"
)

// GatewayTurnCapabilitySecretLabelSelector returns the label selector matching
// controller-provisioned turn capability signing Secrets owned by gatewayID
// (including custom-named signing Secrets).
func GatewayTurnCapabilitySecretLabelSelector(gatewayID string) string {
	return gatewayIDLabelKey + "=" + strings.TrimSpace(gatewayID) + "," + gatewaySecretRoleLabelKey + "=" + turnCapabilitySecretRole
}

// TurnCapabilitySecretResult describes an ensured per-gateway turn capability
// signing key Secret, including whether this call created it, whether it still
// carries the uncommitted provisioning annotation, and the object's Kubernetes
// identity for safe conditional cleanup.
type TurnCapabilitySecretResult struct {
	PublicKeyPEM             string
	KeyID                    string
	Created                  bool
	ProvisioningUnregistered bool
	UID                      string
	ResourceVersion          string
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

func objectIdentity(obj map[string]any) (uid, resourceVersion string) {
	meta, _ := obj["metadata"].(map[string]any)
	uid, _ = meta["uid"].(string)
	resourceVersion, _ = meta["resourceVersion"].(string)
	return uid, resourceVersion
}

func parseExistingTurnCapabilitySecret(obj map[string]any, namespace, gatewayID, secretName string) (pubPEM, kid string, err error) {
	if delTS := objectDeletionTimestamp(obj); delTS != "" {
		return "", "", fmt.Errorf("turn capability secret %s/%s is terminating (deletionTimestamp=%s)", namespace, secretName, delTS)
	}
	meta, _ := obj["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	owner, _ := labels[gatewayIDLabelKey].(string)
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return "", "", fmt.Errorf("turn capability secret %s/%s is missing %q ownership label (expected gateway %q)", namespace, secretName, gatewayIDLabelKey, gatewayID)
	}
	if owner != gatewayID {
		return "", "", fmt.Errorf("turn capability secret %s/%s is owned by gateway %q, not %q", namespace, secretName, owner, gatewayID)
	}
	data, _ := obj["data"].(map[string]any)
	encPriv, _ := data["private-key"].(string)
	if strings.TrimSpace(encPriv) == "" {
		return "", "", fmt.Errorf("turn capability secret %s/%s is missing private-key entry", namespace, secretName)
	}
	rawPriv, err := base64.StdEncoding.DecodeString(encPriv)
	if err != nil {
		return "", "", fmt.Errorf("turn capability secret %s/%s has invalid base64 private-key: %w", namespace, secretName, err)
	}
	priv, err := turncap.ParsePrivateKeyPEM(string(rawPriv))
	if err != nil {
		return "", "", fmt.Errorf("turn capability secret %s/%s has invalid Ed25519 private-key PEM: %w", namespace, secretName, err)
	}
	pub, isEd := priv.Public().(ed25519.PublicKey)
	if !isEd {
		return "", "", fmt.Errorf("turn capability secret %s/%s private-key is not Ed25519", namespace, secretName)
	}
	derivedPubPEM, _, err := encodeTurnKeyPairPEM(pub, priv)
	if err != nil {
		return "", "", fmt.Errorf("turn capability secret %s/%s failed to encode public key: %w", namespace, secretName, err)
	}
	return derivedPubPEM, turncap.KeyIDFromPublicKey(pub), nil
}

// ReadGatewayTurnCapabilitySecret reads and validates an existing per-gateway
// turn capability Secret without creating one. Used after key registration to
// verify the Secret did not rotate in place or get replaced mid-flight.
func (e *AuthSecretEnsurer) ReadGatewayTurnCapabilitySecret(ctx context.Context, namespace, gatewayID, secretName string) (TurnCapabilitySecretResult, bool, error) {
	if e == nil || e.Client == nil {
		return TurnCapabilitySecretResult{}, false, errors.New("auth secret ensurer client is nil")
	}
	gatewayID = strings.TrimSpace(gatewayID)
	if gatewayID == "" {
		return TurnCapabilitySecretResult{}, false, errors.New("gatewayID is required")
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		secretName = DefaultGatewayTurnCapabilitySecretName(gatewayID)
	}
	obj, found, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil || !found {
		return TurnCapabilitySecretResult{}, found, err
	}
	pub, k, parseErr := parseExistingTurnCapabilitySecret(obj, namespace, gatewayID, secretName)
	if parseErr != nil {
		return TurnCapabilitySecretResult{}, true, parseErr
	}
	uid, rv := objectIdentity(obj)
	return TurnCapabilitySecretResult{
		PublicKeyPEM:             pub,
		KeyID:                    k,
		Created:                  false,
		ProvisioningUnregistered: isProvisioningUnregistered(obj),
		UID:                      uid,
		ResourceVersion:          rv,
	}, true, nil
}

// StampSecretProvisioningAdoption bumps a Secret's resourceVersion via a
// (UID, resourceVersion)-preconditioned merge patch recording an adoption
// marker before key registration. This prevents any stale attempt holding the
// prior resourceVersion from deleting the adopted Secret.
func (e *AuthSecretEnsurer) StampSecretProvisioningAdoption(ctx context.Context, namespace, secretName, uid, resourceVersion, adoptionMarker string) (string, error) {
	if e == nil || e.Client == nil {
		return "", errors.New("auth secret ensurer client is nil")
	}
	secretName = strings.TrimSpace(secretName)
	uid = strings.TrimSpace(uid)
	resourceVersion = strings.TrimSpace(resourceVersion)
	if secretName == "" || uid == "" || resourceVersion == "" {
		return resourceVersion, nil
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	path, err := ResourcePath("v1", "Secret", namespace, secretName)
	if err != nil {
		return "", err
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"uid":             uid,
			"resourceVersion": resourceVersion,
			"annotations": map[string]any{
				ProvisioningAdoptedRevisionAnnotKey: adoptionMarker,
			},
		},
	}
	var updated map[string]any
	if err := e.Client.PatchJSONMerge(ctx, path, patch, &updated); err != nil {
		return "", err
	}
	_, newRV := objectIdentity(updated)
	if newRV == "" {
		newRV = resourceVersion
	}
	return newRV, nil
}

func generateCommitNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ClearSecretProvisioningUnregistered removes the uncommitted provisioning
// annotation from a Secret via a (UID, resourceVersion)-preconditioned merge
// patch once registration/adoption has succeeded, while recording a durable
// random commit nonce (and preserving any adoption revision marker) so a
// concurrent stale DeleteOwnedGatewaySecret detects ownership transfer on 409.
func (e *AuthSecretEnsurer) ClearSecretProvisioningUnregistered(ctx context.Context, namespace, secretName, uid, resourceVersion string) (string, error) {
	if e == nil || e.Client == nil {
		return "", errors.New("auth secret ensurer client is nil")
	}
	secretName = strings.TrimSpace(secretName)
	uid = strings.TrimSpace(uid)
	resourceVersion = strings.TrimSpace(resourceVersion)
	if secretName == "" || uid == "" || resourceVersion == "" {
		return resourceVersion, nil
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	path, err := ResourcePath("v1", "Secret", namespace, secretName)
	if err != nil {
		return "", err
	}
	nonce, err := generateCommitNonce()
	if err != nil {
		return "", err
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"uid":             uid,
			"resourceVersion": resourceVersion,
			"annotations": map[string]any{
				ProvisioningUnregisteredAnnotKey:   nil,
				ProvisioningCommittedNonceAnnotKey: nonce,
			},
		},
	}
	var updated map[string]any
	if err := e.Client.PatchJSONMerge(ctx, path, patch, &updated); err != nil {
		return "", err
	}
	_, newRV := objectIdentity(updated)
	if newRV == "" {
		newRV = resourceVersion
	}
	return newRV, nil
}

// EnsureGatewayTurnCapabilitySecretWithResult idempotently ensures an Ed25519
// signing keypair in secretName (falling back to the default per-gateway secret
// name when empty) for gatewayID inside namespace, validating gateway ownership
// and returning creation/UID metadata for safe conditional cleanup.
func (e *AuthSecretEnsurer) EnsureGatewayTurnCapabilitySecretWithResult(ctx context.Context, namespace, gatewayID, secretName string) (TurnCapabilitySecretResult, error) {
	if e == nil || e.Client == nil {
		return TurnCapabilitySecretResult{}, errors.New("auth secret ensurer client is nil")
	}
	gatewayID = strings.TrimSpace(gatewayID)
	if gatewayID == "" {
		return TurnCapabilitySecretResult{}, errors.New("gatewayID is required")
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	secretName = strings.TrimSpace(secretName)
	if secretName == "" {
		secretName = DefaultGatewayTurnCapabilitySecretName(gatewayID)
	}
	obj, found, err := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
	if err != nil {
		return TurnCapabilitySecretResult{}, err
	}
	if found {
		pub, k, parseErr := parseExistingTurnCapabilitySecret(obj, namespace, gatewayID, secretName)
		if parseErr != nil {
			return TurnCapabilitySecretResult{}, parseErr
		}
		uid, rv := objectIdentity(obj)
		return TurnCapabilitySecretResult{
			PublicKeyPEM:             pub,
			KeyID:                    k,
			Created:                  false,
			ProvisioningUnregistered: isProvisioningUnregistered(obj),
			UID:                      uid,
			ResourceVersion:          rv,
		}, nil
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return TurnCapabilitySecretResult{}, err
	}
	pubPEM, privPEM, err := encodeTurnKeyPairPEM(pub, priv)
	if err != nil {
		return TurnCapabilitySecretResult{}, err
	}
	kid := turncap.KeyIDFromPublicKey(pub)
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": namespace,
			"labels": map[string]string{
				"app.kubernetes.io/part-of":    "octogee-gateway",
				"app.kubernetes.io/managed-by": "glm-controller",
				gatewayIDLabelKey:              gatewayID,
				gatewaySecretRoleLabelKey:      turnCapabilitySecretRole,
			},
			"annotations": map[string]string{
				ProvisioningUnregisteredAnnotKey: "true",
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
		return TurnCapabilitySecretResult{}, err
	}
	var createdObj map[string]any
	if err := e.Client.Create(ctx, path, manifest, &createdObj); err != nil {
		if IsAlreadyExistsError(err) || IsConflictError(err) {
			existing, exFound, readErr := e.Client.GetResource(ctx, "v1", "Secret", namespace, secretName)
			if readErr != nil {
				return TurnCapabilitySecretResult{}, readErr
			}
			if !exFound {
				return TurnCapabilitySecretResult{}, err
			}
			p, k, parseErr := parseExistingTurnCapabilitySecret(existing, namespace, gatewayID, secretName)
			if parseErr != nil {
				return TurnCapabilitySecretResult{}, parseErr
			}
			uid, rv := objectIdentity(existing)
			return TurnCapabilitySecretResult{
				PublicKeyPEM:             p,
				KeyID:                    k,
				Created:                  false,
				ProvisioningUnregistered: isProvisioningUnregistered(existing),
				UID:                      uid,
				ResourceVersion:          rv,
			}, nil
		}
		return TurnCapabilitySecretResult{}, err
	}
	uid, rv := objectIdentity(createdObj)
	return TurnCapabilitySecretResult{
		PublicKeyPEM:             pubPEM,
		KeyID:                    kid,
		Created:                  true,
		ProvisioningUnregistered: true,
		UID:                      uid,
		ResourceVersion:          rv,
	}, nil
}

// DeleteSecretPreconditioned conditionally deletes secretName in namespace
// only if BOTH its Kubernetes UID and resourceVersion match. Missing Secrets
// (404) and precondition mismatches (409 — such as a newer Secret or an
// in-place key rotation that bumped resourceVersion) are treated as benign
// no-ops.
func (e *AuthSecretEnsurer) DeleteSecretPreconditioned(ctx context.Context, namespace, secretName, uid, resourceVersion string) error {
	if e == nil || e.Client == nil {
		return errors.New("auth secret ensurer client is nil")
	}
	secretName = strings.TrimSpace(secretName)
	uid = strings.TrimSpace(uid)
	resourceVersion = strings.TrimSpace(resourceVersion)
	if secretName == "" || uid == "" || resourceVersion == "" {
		return nil
	}
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		namespace = e.Client.Namespace
	}
	path, err := ResourcePath("v1", "Secret", namespace, secretName)
	if err != nil {
		return err
	}
	deleteOpts := map[string]any{
		"apiVersion": "v1",
		"kind":       "DeleteOptions",
		"preconditions": map[string]string{
			"uid":             uid,
			"resourceVersion": resourceVersion,
		},
	}
	_, err = e.Client.DeleteWithOptions(ctx, path, nil, deleteOpts)
	if IsNotFoundError(err) || IsConflictError(err) {
		return nil
	}
	return err
}

// DeleteTurnCapabilitySecretPreconditioned conditionally deletes a turn
// capability Secret only if both its UID and resourceVersion still match.
func (e *AuthSecretEnsurer) DeleteTurnCapabilitySecretPreconditioned(ctx context.Context, namespace, secretName, uid, resourceVersion string) error {
	return e.DeleteSecretPreconditioned(ctx, namespace, secretName, uid, resourceVersion)
}

// EnsureGatewayTurnCapabilitySecretNamed idempotently ensures an Ed25519
// signing keypair in secretName (falling back to the default per-gateway secret
// name when empty) for gatewayID inside namespace so gateways never share a
// global signing key.
func (e *AuthSecretEnsurer) EnsureGatewayTurnCapabilitySecretNamed(ctx context.Context, namespace, gatewayID, secretName string) (pubPEM, kid string, err error) {
	res, err := e.EnsureGatewayTurnCapabilitySecretWithResult(ctx, namespace, gatewayID, secretName)
	if err != nil {
		return "", "", err
	}
	return res.PublicKeyPEM, res.KeyID, nil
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

func isLegacyManagedGlobalTurnCapSecret(obj map[string]any) bool {
	meta, _ := obj["metadata"].(map[string]any)
	labels, _ := meta["labels"].(map[string]any)
	managedBy, _ := labels["app.kubernetes.io/managed-by"].(string)
	managedBy = strings.TrimSpace(managedBy)
	if managedBy != "glm-controller" && managedBy != "octogee-fleet-controller" {
		return false
	}
	if gwIO, _ := labels[gatewayIDLabelKey].(string); strings.TrimSpace(gwIO) != "" {
		return false
	}
	if gwAI, _ := labels["octogee.ai/gateway-id"].(string); strings.TrimSpace(gwAI) != "" {
		return false
	}
	return true
}

func podSpecReferencesSecret(podSpec map[string]any, secretName string) bool {
	if podSpec == nil || secretName == "" {
		return false
	}
	for _, listKey := range []string{"containers", "initContainers", "ephemeralContainers"} {
		containers, _ := podSpec[listKey].([]any)
		for _, rawC := range containers {
			c, _ := rawC.(map[string]any)
			if c == nil {
				continue
			}
			envs, _ := c["env"].([]any)
			for _, rawEnv := range envs {
				envMap, _ := rawEnv.(map[string]any)
				vf, _ := envMap["valueFrom"].(map[string]any)
				ref, _ := vf["secretKeyRef"].(map[string]any)
				if name, _ := ref["name"].(string); name == secretName {
					return true
				}
			}
			envFroms, _ := c["envFrom"].([]any)
			for _, rawEF := range envFroms {
				efMap, _ := rawEF.(map[string]any)
				ref, _ := efMap["secretRef"].(map[string]any)
				if name, _ := ref["name"].(string); name == secretName {
					return true
				}
			}
		}
	}
	volumes, _ := podSpec["volumes"].([]any)
	for _, rawVol := range volumes {
		vol, _ := rawVol.(map[string]any)
		if vol == nil {
			continue
		}
		if sec, _ := vol["secret"].(map[string]any); sec != nil {
			if name, _ := sec["secretName"].(string); name == secretName {
				return true
			}
		}
		if proj, _ := vol["projected"].(map[string]any); proj != nil {
			sources, _ := proj["sources"].([]any)
			for _, rawSrc := range sources {
				src, _ := rawSrc.(map[string]any)
				sec, _ := src["secret"].(map[string]any)
				if name, _ := sec["name"].(string); name == secretName {
					return true
				}
			}
		}
	}
	return false
}

func intField(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	default:
		return 0
	}
}

func replicaSetIsActive(rs K8sObject) bool {
	if intField(rs.Spec, "replicas") > 0 {
		return true
	}
	for _, k := range []string{"replicas", "readyReplicas", "availableReplicas"} {
		if intField(rs.Status, k) > 0 {
			return true
		}
	}
	return false
}

func templatePodSpec(spec map[string]any) map[string]any {
	tmpl, _ := spec["template"].(map[string]any)
	podSpec, _ := tmpl["spec"].(map[string]any)
	return podSpec
}

func namespaceWorkloadsReferenceSecret(ctx context.Context, client *Client, namespace, secretName string) (bool, error) {
	deps, err := client.ListResources(ctx, "apps/v1", "Deployment", namespace, "")
	if err != nil {
		return false, fmt.Errorf("list deployments in %s: %w", namespace, err)
	}
	if deps != nil {
		for _, dep := range deps.Items {
			if podSpecReferencesSecret(templatePodSpec(dep.Spec), secretName) {
				return true, nil
			}
		}
	}
	rss, err := client.ListResources(ctx, "apps/v1", "ReplicaSet", namespace, "")
	if err != nil {
		return false, fmt.Errorf("list replicasets in %s: %w", namespace, err)
	}
	if rss != nil {
		for _, rs := range rss.Items {
			if replicaSetIsActive(rs) && podSpecReferencesSecret(templatePodSpec(rs.Spec), secretName) {
				return true, nil
			}
		}
	}
	pods, err := client.ListResources(ctx, "v1", "Pod", namespace, "")
	if err != nil {
		return false, fmt.Errorf("list pods in %s: %w", namespace, err)
	}
	if pods != nil {
		for _, pod := range pods.Items {
			phase, _ := pod.Status["phase"].(string)
			if phase == "Succeeded" || phase == "Failed" {
				continue
			}
			if podSpecReferencesSecret(pod.Spec, secretName) {
				return true, nil
			}
		}
	}
	return false, nil
}

// CleanupLegacyGlobalTurnCapabilitySecretIfUnused removes a pre-existing
// controller-managed copy of the legacy global gateway-turn-capability Secret
// from gatewayNS (when distinct from controlPlaneNS) ONLY after verifying that
// zero Deployments, active ReplicaSets, or non-terminal Pods in gatewayNS still
// reference it. Deletion strictly requires both UID and resourceVersion
// preconditions and skips deletion when either is absent.
func (e *SharedGatewaySecretsEnsurer) CleanupLegacyGlobalTurnCapabilitySecretIfUnused(ctx context.Context, controlPlaneNS, gatewayNS string) error {
	if e == nil || e.Client == nil {
		return nil
	}
	controlPlaneNS = strings.TrimSpace(controlPlaneNS)
	gatewayNS = strings.TrimSpace(gatewayNS)
	if gatewayNS == "" || (controlPlaneNS != "" && controlPlaneNS == gatewayNS) {
		return nil
	}
	path, err := ResourcePath("v1", "Secret", gatewayNS, LegacyGlobalTurnCapSecretName)
	if err != nil {
		return err
	}
	var initialUID string
	var lastConflictErr error
	for attempt := 0; attempt < maxOwnedSecretDeleteAttempts; attempt++ {
		dst, dstFound, err := e.Client.GetResource(ctx, "v1", "Secret", gatewayNS, LegacyGlobalTurnCapSecretName)
		if err != nil || !dstFound {
			return err
		}
		if !isLegacyManagedGlobalTurnCapSecret(dst) {
			return nil
		}
		uid, rv := objectIdentity(dst)
		uid = strings.TrimSpace(uid)
		rv = strings.TrimSpace(rv)
		if uid == "" || rv == "" {
			// Refuse un-preconditioned deletion when object identity is incomplete.
			return nil
		}
		if initialUID != "" && uid != initialUID {
			return nil
		}
		if initialUID == "" {
			initialUID = uid
		}
		inUse, err := namespaceWorkloadsReferenceSecret(ctx, e.Client, gatewayNS, LegacyGlobalTurnCapSecretName)
		if err != nil {
			return fmt.Errorf("check workload references to %s/%s: %w", gatewayNS, LegacyGlobalTurnCapSecretName, err)
		}
		if inUse {
			return nil
		}
		deleteOpts := map[string]any{
			"apiVersion": "v1",
			"kind":       "DeleteOptions",
			"preconditions": map[string]string{
				"uid":             uid,
				"resourceVersion": rv,
			},
		}
		_, err = e.Client.DeleteWithOptions(ctx, path, nil, deleteOpts)
		if err == nil || IsNotFoundError(err) {
			return nil
		}
		if IsConflictError(err) {
			lastConflictErr = err
			continue
		}
		return fmt.Errorf("delete legacy global turn capability secret %s/%s: %w", gatewayNS, LegacyGlobalTurnCapSecretName, err)
	}
	return fmt.Errorf("delete legacy global turn capability secret %s/%s after %d attempts: %w", gatewayNS, LegacyGlobalTurnCapSecretName, maxOwnedSecretDeleteAttempts, lastConflictErr)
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
