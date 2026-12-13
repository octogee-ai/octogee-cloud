package k8sauth

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	OperatorKeyIssuer           = "octogee-operator-key"
	OperatorTokenMaxSeconds     = 3600
	OperatorTokenClockSkew      = 60 * time.Second
	defaultOperatorTokenSeconds = 600
)

type SignOperatorTokenOptions struct {
	PrivateKeyPEM string
	Subject       string
	Audience      *string
	Now           func() time.Time
	Lifetime      time.Duration
}

type VerifyOperatorTokenOptions struct {
	Audience             string
	HasAudience          bool
	Env                  map[string]string
	AllowUnboundAudience bool
}

type operatorTokenHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type operatorTokenClaims struct {
	Iss string  `json:"iss"`
	Sub string  `json:"sub"`
	Iat int64   `json:"iat"`
	Exp int64   `json:"exp"`
	Aud *string `json:"aud,omitempty"`
}

func OperatorTokenAudienceFromEnvironment(env map[string]string) string {
	var raw string
	if env != nil {
		raw = env["FLEET_OPERATOR_TOKEN_AUDIENCE"]
	} else {
		raw = os.Getenv("FLEET_OPERATOR_TOKEN_AUDIENCE")
	}
	return strings.TrimSpace(raw)
}

func ParseOperatorPrivateKey(pemStr string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("the operator private key is not valid PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse operator private key: %w", err)
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("the operator key must be an Ed25519 private key")
	}
	return key, nil
}

func ParseOperatorPublicKey(pemStr string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("the operator public key is not valid PEM")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse operator public key: %w", err)
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("the operator key must be an Ed25519 public key")
	}
	return key, nil
}

func SignOperatorToken(opts SignOperatorTokenOptions) (string, error) {
	if strings.TrimSpace(opts.Subject) == "" {
		return "", errors.New("the operator token names no operator")
	}
	var audiencePtr *string
	if opts.Audience != nil {
		trimmed := strings.TrimSpace(*opts.Audience)
		if trimmed == "" {
			return "", errors.New("the operator token names an empty audience")
		}
		audiencePtr = &trimmed
	}
	privKey, err := ParseOperatorPrivateKey(opts.PrivateKeyPEM)
	if err != nil {
		return "", err
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	issuedAt := nowFn().UnixMilli() / 1000
	lifetimeSeconds := int64(defaultOperatorTokenSeconds)
	if opts.Lifetime > 0 {
		lifetimeSeconds = int64(opts.Lifetime / time.Second)
	}

	headerBytes, err := json.Marshal(operatorTokenHeader{Alg: "EdDSA", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(operatorTokenClaims{
		Iss: OperatorKeyIssuer,
		Sub: opts.Subject,
		Iat: issuedAt,
		Exp: issuedAt + lifetimeSeconds,
		Aud: audiencePtr,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	sig := ed25519.Sign(privKey, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func decodeJWTSegment(segment string) (map[string]any, error) {
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return nil, errors.New("the operator token segment is not valid base64url")
	}
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, errors.New("the operator token segment is not an object")
	}
	return obj, nil
}

func VerifyOperatorToken(token string, key ed25519.PublicKey, now time.Time, opts VerifyOperatorTokenOptions) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", errors.New("the bearer is not a JWT")
	}
	header, err := decodeJWTSegment(parts[0])
	if err != nil {
		return "", err
	}
	if header["alg"] != "EdDSA" {
		return "", errors.New("the operator token is not signed with EdDSA")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("the operator token signature does not match the operator key")
	}
	signingInput := parts[0] + "." + parts[1]
	if !ed25519.Verify(key, []byte(signingInput), sig) {
		return "", errors.New("the operator token signature does not match the operator key")
	}

	claims, err := decodeJWTSegment(parts[1])
	if err != nil {
		return "", err
	}
	if claims["iss"] != OperatorKeyIssuer {
		return "", errors.New("the operator token has the wrong issuer")
	}
	sub, ok := claims["sub"].(string)
	if !ok || strings.TrimSpace(sub) == "" {
		return "", errors.New("the operator token names no operator")
	}

	if err := assertOperatorAudience(claims, opts); err != nil {
		return "", err
	}
	if err := assertOperatorLifetime(claims, now); err != nil {
		return "", err
	}
	return sub, nil
}

func assertOperatorAudience(claims map[string]any, opts VerifyOperatorTokenOptions) error {
	audVal, hasAud := claims["aud"]
	var audStr string
	if hasAud {
		s, ok := audVal.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return errors.New("the operator token has an invalid audience")
		}
		audStr = s
	}

	var expected string
	if opts.HasAudience || opts.Audience != "" {
		expected = strings.TrimSpace(opts.Audience)
	} else {
		expected = OperatorTokenAudienceFromEnvironment(opts.Env)
	}

	if expected != "" {
		if !hasAud {
			return errors.New("the operator token has no audience")
		}
		if audStr != expected {
			return errors.New("the operator token audience does not match")
		}
		return nil
	}

	if hasAud {
		return errors.New("the operator token audience does not match")
	}
	if !opts.AllowUnboundAudience {
		return errors.New("operator token audience is not configured")
	}
	return nil
}

func jsonFloat64(val any) (float64, bool) {
	num, ok := val.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := num.Float64()
	if err != nil {
		return 0, false
	}
	return f, true
}

func assertOperatorLifetime(claims map[string]any, now time.Time) error {
	iat, okIat := jsonFloat64(claims["iat"])
	exp, okExp := jsonFloat64(claims["exp"])
	if !okIat || !okExp {
		return errors.New("the operator token has no lifetime")
	}
	if exp-iat > OperatorTokenMaxSeconds {
		return errors.New("the operator token lives longer than an hour")
	}
	nowMs := float64(now.UnixMilli())
	if iat*1000 > nowMs+float64(OperatorTokenClockSkew/time.Millisecond) {
		return errors.New("the operator token was issued in the future")
	}
	if exp*1000 <= nowMs {
		return errors.New("the operator token has expired")
	}
	return nil
}
