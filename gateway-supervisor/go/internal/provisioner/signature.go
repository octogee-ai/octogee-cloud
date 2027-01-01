package provisioner

import (
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/fleethttpauth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	SignatureHeader            = fleethttpauth.SignatureHeader
	FleetHTTPSignatureWindowMs = fleethttpauth.FleetHTTPSignatureWindowMs
	InternalServiceKeyHeader   = "X-Internal-Service-Key"
	DefaultMaxJSONBodyBytes    = 1 << 20
	SchedulerMaxJSONBodyBytes  = 9 << 20
)

type FleetHTTPRequest = fleethttpauth.FleetHTTPRequest

func GatewayScopedJobID(jobID, gatewayID string) string {
	return fleethttpauth.GatewayScopedJobID(jobID, gatewayID)
}

func SourceActivationReadinessJobID(migrationID, gatewayID string) string {
	return GatewayScopedJobID("source-activation-ready/"+migrationID, gatewayID)
}

func HeldNativeSourceReconcileJobID(migrationID, gatewayID string) string {
	return GatewayScopedJobID("held-native-source-reconcile/"+migrationID, gatewayID)
}

func PrepareSleepJobID(epoch int64, gatewayID string) string {
	return GatewayScopedJobID("sleep-prep-"+strconv.FormatInt(epoch, 10), gatewayID)
}

func PostWakeJobID(epoch int64, gatewayID string) string {
	return GatewayScopedJobID("post-wake-"+strconv.FormatInt(epoch, 10), gatewayID)
}

func ArchiveHomeJobID(epoch int64, gatewayID string) string {
	return fleethttpauth.ArchiveHomeJobID(epoch, gatewayID)
}

func CanonicalHTTPPayload(req FleetHTTPRequest, timestampMs int64) string {
	return fleethttpauth.CanonicalHTTPPayload(req, timestampMs)
}

func NormalizeKeyMaterial(raw string) string {
	return fleethttpauth.NormalizeKeyMaterial(raw)
}

func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	return fleethttpauth.ParseEd25519PublicKey(raw)
}

func SignFleetHTTPRequest(priv ed25519.PrivateKey, req FleetHTTPRequest, nowMs int64) string {
	return fleethttpauth.SignFleetHTTPRequest(priv, req, nowMs)
}

func VerifyFleetHTTPRequest(publicKeyMaterial string, req FleetHTTPRequest, headerValue string, nowMs int64) bool {
	return fleethttpauth.VerifyFleetHTTPRequest(publicKeyMaterial, req, headerValue, nowMs)
}

func readLimitedRawBody(r *http.Request, maxBytes int64) (string, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBodyBytes
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("request body exceeds %d bytes", maxBytes)
	}
	return string(data), nil
}

func requestPathForSignature(r *http.Request) string {
	if r.URL != nil && r.URL.RequestURI() != "" {
		return r.URL.RequestURI()
	}
	return r.RequestURI
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func constantTimeEquals(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

type SignedMigrationEnvelope struct {
	MigrationID string
	Slug        string
	RawBody     string
	Parsed      map[string]any
}

func ParseAndVerifyMigrationBody(
	w http.ResponseWriter,
	r *http.Request,
	pathGatewayID string,
	publicKey string,
	gatewayID string,
	logFn func(string),
	scopeJobID func(migrationID, gatewayID string) string,
	maxBytes int64,
	nowMs func() int64,
) (*SignedMigrationEnvelope, bool) {
	if scopeJobID == nil {
		scopeJobID = GatewayScopedJobID
	}
	if nowMs == nil {
		nowMs = func() int64 { return time.Now().UnixMilli() }
	}
	rawBody, err := readLimitedRawBody(r, maxBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return nil, false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawBody), &parsed); err != nil || parsed == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON body"})
		return nil, false
	}
	migrationID, _ := parsed["migrationId"].(string)
	slug, _ := parsed["slug"].(string)
	if migrationID == "" || slug == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing migrationId/slug"})
		return nil, false
	}
	if !identity.IsValidUsername(slug) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid slug"})
		return nil, false
	}
	reqPath := requestPathForSignature(r)
	sigValid := VerifyFleetHTTPRequest(publicKey, FleetHTTPRequest{
		Method:  r.Method,
		Path:    reqPath,
		JobID:   scopeJobID(migrationID, gatewayID),
		RawBody: rawBody,
	}, r.Header.Get(SignatureHeader), nowMs())
	if !sigValid {
		if logFn != nil {
			logFn(fmt.Sprintf("[migration-http] bad signature migrationId=%s slug=%s", migrationID, slug))
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return nil, false
	}
	if pathGatewayID != "" && pathGatewayID != gatewayID {
		if logFn != nil {
			logFn(fmt.Sprintf("[fleet-http] rejecting request addressing gateway %s on gateway %s", pathGatewayID, gatewayID))
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "gatewayId does not address this gateway"})
		return nil, false
	}
	return &SignedMigrationEnvelope{
		MigrationID: migrationID,
		Slug:        slug,
		RawBody:     rawBody,
		Parsed:      parsed,
	}, true
}

func jsonNumberFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}
