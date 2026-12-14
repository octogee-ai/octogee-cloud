package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

const googlePublicKeysURL = "https://www.googleapis.com/oauth2/v3/certs"

var (
	errSigningKeysUnavailable = errors.New("Google signing keys unavailable")
	errUnverifiedToken        = errors.New("unverified Google identity")
	googleSigningKeys         = &signingKeys{client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, now: time.Now}
)

// Only public signing keys are shared. The VM binding and time window are
// checked on every request, including when a projected identity rotates.
type signingKeys struct {
	client  *http.Client
	now     func() time.Time
	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

func (s *signingKeys) publicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, errSigningKeysUnavailable
	}
	// Allow key rotation without a fresh network request per unknown key ID.
	age := s.now().Sub(s.fetched)
	if age < 5*time.Minute {
		if key := s.keys[kid]; key != nil {
			return key, nil
		}
		if age < 30*time.Second {
			return nil, errUnverifiedToken
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, googlePublicKeysURL, nil)
	if err != nil {
		return nil, errSigningKeysUnavailable
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, errSigningKeysUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errSigningKeysUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	var set struct {
		Keys []struct{ Kid, Kty, Use, Alg, N, E string }
	}
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &set) != nil {
		return nil, errSigningKeysUnavailable
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Use != "sig" || k.Alg != "RS256" || k.Kid == "" {
			continue
		}
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(n) < 256 || len(n) > 1024 {
			continue
		}
		e, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(e) > 4 {
			continue
		}
		exponent := new(big.Int).SetBytes(e).Int64()
		if exponent < 3 || exponent > 1<<31-1 || exponent%2 == 0 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent)}
	}
	if len(keys) == 0 {
		return nil, errSigningKeysUnavailable
	}
	s.keys = keys
	s.fetched = s.now()
	if key := keys[kid]; key != nil {
		return key, nil
	}
	return nil, errUnverifiedToken
}

func (s *signingKeys) verify(ctx context.Context, token, audience string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || audience == "" {
		return nil, errUnverifiedToken
	}
	head, err := base64.RawURLEncoding.DecodeString(parts[0])
	var header struct{ Alg, Kid string }
	if err != nil || json.Unmarshal(head, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return nil, errUnverifiedToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return nil, errUnverifiedToken
	}
	key, err := s.publicKey(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		return nil, errUnverifiedToken
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err != nil || json.Unmarshal(body, &claims) != nil || claims["aud"] != audience {
		return nil, errUnverifiedToken
	}
	now := float64(s.now().Unix())
	exp, _ := claims["exp"].(float64)
	iat, _ := claims["iat"].(float64)
	if exp <= now || iat <= 0 || iat > now+300 || exp <= iat || exp > now+86400 {
		return nil, errUnverifiedToken
	}
	if value, exists := claims["nbf"]; exists {
		if nbf, ok := value.(float64); !ok || nbf > now {
			return nil, errUnverifiedToken
		}
	}
	return claims, nil
}
