package fleethttpauth

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"strconv"
	"strings"
)

const (
	SignatureHeader            = "X-Fleet-Controller-Signature"
	FleetHTTPSignatureWindowMs = 60_000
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

func ArchiveHomeJobID(epoch int64, gatewayID string) string {
	return GatewayScopedJobID("archive-home-"+strconv.FormatInt(epoch, 10), gatewayID)
}

func ClaimJobID(gatewayID string) string {
	return GatewayScopedJobID("claim", gatewayID)
}

func ClaimEdgeJobID(gatewayID string) string {
	return GatewayScopedJobID("claim-edge", gatewayID)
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

func VerifyFleetHTTPRequestAnyJobID(publicKeyMaterial string, req FleetHTTPRequest, jobIDs []string, headerValue string, nowMs int64) bool {
	for _, jobID := range jobIDs {
		if strings.TrimSpace(jobID) == "" {
			continue
		}
		candidate := req
		candidate.JobID = jobID
		if VerifyFleetHTTPRequest(publicKeyMaterial, candidate, headerValue, nowMs) {
			return true
		}
	}
	return false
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
