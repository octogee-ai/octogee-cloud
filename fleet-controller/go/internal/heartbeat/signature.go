package heartbeat

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	SignatureHeader            = "X-Fleet-Controller-Signature"
	FleetStatePath             = "/fleet-state"
	FleetHTTPSignatureWindowMs = int64(60_000)
)

var (
	httpSigRe = regexp.MustCompile(`^(\d{1,16})\.([A-Za-z0-9_-]+)$`)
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

func CanonicalPayload(jobID, rawBody string) string {
	return jobID + "\n" + rawBody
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

func normalizeKeyBytes(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.ReplaceAll(trimmed, `\n`, "\n")
	if strings.Contains(trimmed, "-----BEGIN ") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM key material")
		}
		return block.Bytes, nil
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		s := string(decoded)
		if strings.Contains(s, "-----BEGIN ") {
			block, _ := pem.Decode(decoded)
			if block == nil {
				return nil, errors.New("invalid base64-wrapped PEM key")
			}
			return block.Bytes, nil
		}
		return decoded, nil
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(trimmed); err == nil {
		return decoded, nil
	}
	return nil, errors.New("unrecognized Ed25519 key material")
}

func ParseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	der, err := normalizeKeyBytes(raw)
	if err != nil {
		return nil, err
	}
	if len(der) == ed25519.SeedSize {
		return ed25519.NewKeyFromSeed(der), nil
	}
	if len(der) == ed25519.PrivateKeySize {
		return ed25519.PrivateKey(der), nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("parse PKCS8 Ed25519 private key: %w", err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("PKCS8 private key is not Ed25519")
	}
	return priv, nil
}

func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	der, err := normalizeKeyBytes(raw)
	if err != nil {
		return nil, err
	}
	if len(der) == ed25519.PublicKeySize {
		return ed25519.PublicKey(der), nil
	}
	parsed, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("parse PKIX Ed25519 public key: %w", err)
	}
	pub, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("PKIX public key is not Ed25519")
	}
	return pub, nil
}

func SignFleetRequest(privateKeyRaw, jobID, rawBody string) (string, error) {
	priv, err := ParseEd25519PrivateKey(privateKeyRaw)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(priv, []byte(CanonicalPayload(jobID, rawBody)))
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

func SignFleetHTTPRequest(privateKeyRaw string, req FleetHTTPRequest, nowMs int64) (string, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	priv, err := ParseEd25519PrivateKey(privateKeyRaw)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(priv, []byte(CanonicalHTTPPayload(req, nowMs)))
	return strconv.FormatInt(nowMs, 10) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func VerifyFleetHTTPRequest(publicKeyRaw string, req FleetHTTPRequest, headerValue string, nowMs int64) bool {
	if strings.TrimSpace(req.Method) == "" ||
		!strings.HasPrefix(req.Path, "/") ||
		strings.TrimSpace(req.JobID) == "" ||
		strings.ContainsAny(req.Method, "\r\n") ||
		strings.ContainsAny(req.Path, "\r\n") ||
		strings.ContainsAny(req.JobID, "\r\n") {
		return false
	}
	m := httpSigRe.FindStringSubmatch(headerValue)
	if len(m) != 3 {
		return false
	}
	ts, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return false
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	diff := nowMs - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > FleetHTTPSignatureWindowMs {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(m[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicKeyRaw)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, []byte(CanonicalHTTPPayload(req, ts)), sig)
}

func VerifyFleetRequest(publicKeyRaw, jobID, rawBody, headerValue string) bool {
	if headerValue == "" {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(headerValue)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	pub, err := ParseEd25519PublicKey(publicKeyRaw)
	if err != nil {
		return false
	}
	return ed25519.Verify(pub, []byte(CanonicalPayload(jobID, rawBody)), sig)
}

func SendSignedFleetHTTPWithLegacyFallback[T any](
	privateKeyRaw string,
	req FleetHTTPRequest,
	nowMs int64,
	send func(signature string) (status int, result T, drain func(), err error),
) (T, error) {
	var zero T
	v1Sig, err := SignFleetHTTPRequest(privateKeyRaw, req, nowMs)
	if err != nil {
		return zero, err
	}
	status, res, drain, err := send(v1Sig)
	if err != nil {
		return zero, err
	}
	if status != 401 {
		return res, nil
	}
	if drain != nil {
		drain()
	}
	legacySig, err := SignFleetRequest(privateKeyRaw, req.JobID, req.RawBody)
	if err != nil {
		return zero, err
	}
	_, legacyRes, _, err := send(legacySig)
	return legacyRes, err
}
