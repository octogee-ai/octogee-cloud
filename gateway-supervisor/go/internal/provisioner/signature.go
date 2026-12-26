package provisioner

import (
	"crypto/ed25519"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	SignatureHeader            = "X-Fleet-Controller-Signature"
	FleetHTTPSignatureWindowMs = 60_000
	InternalServiceKeyHeader   = "X-Internal-Service-Key"
	DefaultMaxJSONBodyBytes    = 1 << 20
	SchedulerMaxJSONBodyBytes  = 9 << 20
)

type FleetHTTPRequest struct {
	Method  string
	Path    string
	JobID   string
	RawBody string
}

func GatewayScopedJobID(jobID, gatewayID string) string {
	return jobID + "@" + gatewayID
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

func CanonicalHTTPPayload(req FleetHTTPRequest, timestampMs int64) string {
	return strings.Join([]string{
		"octogee-fleet-http-v1",
		strings.ToUpper(req.Method),
		req.Path,
		strconv.FormatInt(timestampMs, 10),
		req.JobID,
		req.RawBody,
	}, "\n")
}

func NormalizeKeyMaterial(raw string) string {
	val := strings.ReplaceAll(strings.TrimSpace(raw), `\n`, "\n")
	if strings.Contains(val, "-----BEGIN ") {
		return val
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding, base64.RawStdEncoding} {
		decoded, err := enc.DecodeString(val)
		if err != nil {
			continue
		}
		text := strings.ReplaceAll(strings.TrimSpace(string(decoded)), `\n`, "\n")
		if strings.Contains(text, "-----BEGIN ") {
			return text
		}
	}
	return val
}

func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	normalized := NormalizeKeyMaterial(raw)
	if normalized == "" {
		return nil, errors.New("empty public key")
	}
	if block, _ := pem.Decode([]byte(normalized)); block != nil {
		pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		pub, ok := pubAny.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("public key is not Ed25519")
		}
		return pub, nil
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding, base64.RawStdEncoding} {
		decoded, err := enc.DecodeString(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		if len(decoded) == ed25519.PublicKeySize {
			return ed25519.PublicKey(decoded), nil
		}
		if pubAny, err := x509.ParsePKIXPublicKey(decoded); err == nil {
			if pub, ok := pubAny.(ed25519.PublicKey); ok {
				return pub, nil
			}
		}
	}
	return nil, errors.New("unsupported Ed25519 public key format")
}

func SignFleetHTTPRequest(priv ed25519.PrivateKey, req FleetHTTPRequest, nowMs int64) string {
	payload := CanonicalHTTPPayload(req, nowMs)
	sig := ed25519.Sign(priv, []byte(payload))
	return strconv.FormatInt(nowMs, 10) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func VerifyFleetHTTPRequest(publicKeyMaterial string, req FleetHTTPRequest, headerValue string, nowMs int64) bool {
	if strings.TrimSpace(req.Method) == "" ||
		!strings.HasPrefix(req.Path, "/") ||
		strings.TrimSpace(req.JobID) == "" ||
		strings.ContainsAny(req.Method, "\r\n") ||
		strings.ContainsAny(req.Path, "\r\n") ||
		strings.ContainsAny(req.JobID, "\r\n") {
		return false
	}
	dotIdx := strings.IndexByte(headerValue, '.')
	if dotIdx <= 0 || dotIdx > 16 {
		return false
	}
	tsPart := headerValue[:dotIdx]
	sigPart := headerValue[dotIdx+1:]
	if tsPart == "" || sigPart == "" {
		return false
	}
	for i := 0; i < len(tsPart); i++ {
		if tsPart[i] < '0' || tsPart[i] > '9' {
			return false
		}
	}
	ts, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil {
		return false
	}
	diff := nowMs - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > FleetHTTPSignatureWindowMs {
		return false
	}
	sig, err := decodeBase64URLFlexible(sigPart)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicKeyMaterial)
	if err != nil {
		return false
	}
	payload := CanonicalHTTPPayload(req, ts)
	return ed25519.Verify(pub, []byte(payload), sig)
}

func decodeBase64URLFlexible(raw string) ([]byte, error) {
	if raw == "" {
		return nil, errors.New("empty signature")
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return nil, errors.New("invalid base64url character")
		}
	}
	return base64.RawURLEncoding.DecodeString(raw)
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
