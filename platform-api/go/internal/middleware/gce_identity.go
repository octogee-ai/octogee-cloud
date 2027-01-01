package middleware

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
	"golang.org/x/sync/singleflight"
)

const (
	defaultGoogleJWKSURL         = "https://www.googleapis.com/oauth2/v3/certs"
	defaultGCECacheTTL           = 30 * time.Second
	defaultGCECacheMaxItems      = 1000
	defaultJWKSCacheMaxAge       = 5 * time.Minute
	defaultJWKSMissCooldown      = 15 * time.Second
	defaultJWKSErrorRetryBackoff = 5 * time.Second
)

var googleTokenIssuers = map[string]struct{}{
	"https://accounts.google.com": {},
	"accounts.google.com":         {},
}

type ComputeInstanceIdentity struct {
	ProjectID    string
	Zone         string
	InstanceID   string
	InstanceName string
}

type ExtendedReviewResult struct {
	k8sauth.ReviewResult
	ComputeInstance *ComputeInstanceIdentity
	// Internal category only. No claims, remote errors, or request data.
	rejection string
}

type ReviewOptions = k8sauth.ReviewOptions

type Reviewer func(ctx context.Context, jwt string, opts ...ReviewOptions) (ExtendedReviewResult, error)

type VerifyGoogleIDTokenFunc func(ctx context.Context, idToken, audience string) (map[string]any, error)

type GatewayVMIdentityConfig struct {
	ServiceAccountEmail string
	ProjectID           string
}

type GCEIdentityReviewerOptions struct {
	Audience             string
	ProjectID            string
	ServiceAccountEmail  string
	Namespace            string
	Verify               VerifyGoogleIDTokenFunc
	HTTPClient           *http.Client
	JWKSURL              string
	Now                  func() time.Time
	CacheTTL             time.Duration
	CacheMaxEntries      int
	DisableSidecarBroker bool
}

// RejectGCESidecarBrokerFromEnv reports whether OCTOGEE_REJECT_GCE_SIDECAR_BROKER
// is enabled to block GCE instance metadata JWTs on SidecarBroker routes.
func RejectGCESidecarBrokerFromEnv(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	v := strings.ToLower(strings.TrimSpace(getenv("OCTOGEE_REJECT_GCE_SIDECAR_BROKER")))
	return v == "true" || v == "1"
}

// AllowGCEUnmigratedSidecarRoutesFromEnv reports whether
// OCTOGEE_ALLOW_GCE_UNMIGRATED_SIDECAR_ROUTES explicitly allows verified GCE
// instance-identity JWTs on SidecarBroker routes that do not yet have a
// dedicated VM-only proof when OCTOGEE_REJECT_GCE_SIDECAR_BROKER is enabled.
func AllowGCEUnmigratedSidecarRoutesFromEnv(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	v := strings.ToLower(strings.TrimSpace(getenv("OCTOGEE_ALLOW_GCE_UNMIGRATED_SIDECAR_ROUTES")))
	return v == "true" || v == "1"
}

func JWTIssuer(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var payload struct {
		Iss any `json:"iss"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	iss, _ := payload.Iss.(string)
	return iss
}

func IsGoogleIssuedJWT(token string) bool {
	_, ok := googleTokenIssuers[JWTIssuer(token)]
	return ok
}

func ParseGatewayVMIdentity(getenv func(string) string) (*GatewayVMIdentityConfig, error) {
	email := strings.TrimSpace(getenv("GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL"))
	projectID := strings.TrimSpace(getenv("GATEWAY_COMPUTER_PROJECT_ID"))
	if email == "" && projectID == "" {
		return nil, nil
	}
	if email == "" || projectID == "" {
		return nil, errors.New("GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL and GATEWAY_COMPUTER_PROJECT_ID must be set together")
	}
	return &GatewayVMIdentityConfig{
		ServiceAccountEmail: email,
		ProjectID:           projectID,
	}, nil
}

func ServiceAccountLocalPart(email string) string {
	if idx := strings.IndexByte(email, '@'); idx > 0 {
		return email[:idx]
	}
	return email
}

func ComputeInstanceFromPayload(payload map[string]any, expectedProjectID, expectedEmail string) *ComputeInstanceIdentity {
	if payload == nil {
		return nil
	}
	email, _ := payload["email"].(string)
	emailVerified, _ := payload["email_verified"].(bool)
	if email != expectedEmail || !emailVerified {
		return nil
	}
	googleMap, _ := payload["google"].(map[string]any)
	engine, _ := googleMap["compute_engine"].(map[string]any)
	if engine == nil {
		return nil
	}
	projectID, _ := engine["project_id"].(string)
	zone, _ := engine["zone"].(string)
	instanceID, _ := engine["instance_id"].(string)
	instanceName, _ := engine["instance_name"].(string)
	if projectID == "" || zone == "" || instanceID == "" || instanceName == "" {
		return nil
	}
	if projectID != expectedProjectID {
		return nil
	}
	return &ComputeInstanceIdentity{
		ProjectID:    projectID,
		Zone:         zone,
		InstanceID:   instanceID,
		InstanceName: instanceName,
	}
}

type gceCacheEntry struct {
	result ExtendedReviewResult
	at     time.Time
}

type jwksCache struct {
	mu             sync.Mutex
	keys           map[string]*rsa.PublicKey
	fetched        time.Time
	retryMissAfter time.Time
	retryErrAfter  time.Time
	flight         singleflight.Group
	client         *http.Client
	url            string
	now            func() time.Time
}

func (c *jwksCache) getKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.mu.Lock()
	now := c.now()
	if !c.fetched.IsZero() && now.Sub(c.fetched) < defaultJWKSCacheMaxAge {
		if key, ok := c.keys[kid]; ok {
			c.mu.Unlock()
			return key, nil
		}
		if now.Before(c.retryMissAfter) {
			c.mu.Unlock()
			return nil, errors.New("jwks key id not found")
		}
	}
	if now.Before(c.retryErrAfter) {
		c.mu.Unlock()
		return nil, errors.New("jwks fetch backoff")
	}
	c.mu.Unlock()

	ch := c.flight.DoChan("jwks", func() (any, error) {
		c.mu.Lock()
		cur := c.now()
		if !c.fetched.IsZero() && cur.Sub(c.fetched) < defaultJWKSCacheMaxAge && cur.Before(c.retryMissAfter) {
			keys := c.keys
			c.mu.Unlock()
			return keys, nil
		}
		c.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		nextKeys, err := c.fetch(fetchCtx)
		c.mu.Lock()
		at := c.now()
		if err != nil {
			c.retryErrAfter = at.Add(defaultJWKSErrorRetryBackoff)
			c.mu.Unlock()
			return nil, err
		}
		c.keys = nextKeys
		c.fetched = at
		c.retryMissAfter = at.Add(defaultJWKSMissCooldown)
		c.retryErrAfter = time.Time{}
		c.mu.Unlock()
		return nextKeys, nil
	})

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		keys, _ := res.Val.(map[string]*rsa.PublicKey)
		key, ok := keys[kid]
		if !ok {
			return nil, errors.New("jwks key id not found")
		}
		return key, nil
	}
}

func (c *jwksCache) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("jwks fetch failed")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	nextKeys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		nBytes, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			continue
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			continue
		}
		var exp int
		for _, b := range eBytes {
			exp = exp<<8 + int(b)
		}
		if exp <= 0 {
			continue
		}
		nextKeys[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nBytes),
			E: exp,
		}
	}
	return nextKeys, nil
}

var (
	errGoogleKeyLookup = errors.New("Google signing key unavailable")
	errGoogleAudience  = errors.New("audience mismatch")
	errGoogleExpired   = errors.New("token expired")
)

func defaultGoogleVerify(client *http.Client, jwksURL string, now func() time.Time) VerifyGoogleIDTokenFunc {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if jwksURL == "" {
		jwksURL = defaultGoogleJWKSURL
	}
	cache := &jwksCache{
		keys:   make(map[string]*rsa.PublicKey),
		client: client,
		url:    jwksURL,
		now:    now,
	}
	return func(ctx context.Context, idToken, audience string) (map[string]any, error) {
		parts := strings.Split(idToken, ".")
		if len(parts) != 3 {
			return nil, errors.New("invalid jwt shape")
		}
		hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			return nil, err
		}
		var hdr struct {
			Alg string `json:"alg"`
			Kid string `json:"kid"`
		}
		if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
			return nil, err
		}
		if hdr.Alg != "RS256" || hdr.Kid == "" {
			return nil, errors.New("unsupported jwt alg or missing kid")
		}
		key, err := cache.getKey(ctx, hdr.Kid)
		if err != nil {
			return nil, errGoogleKeyLookup
		}
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sigBytes); err != nil {
			return nil, errors.New("jwt signature verification failed")
		}
		payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil, err
		}
		var claims map[string]any
		if err := json.Unmarshal(payloadBytes, &claims); err != nil {
			return nil, err
		}
		aud, _ := claims["aud"].(string)
		if aud != audience {
			return nil, errGoogleAudience
		}
		expFloat, ok := claims["exp"].(float64)
		if !ok || int64(expFloat) <= now().Unix() {
			return nil, errGoogleExpired
		}
		return claims, nil
	}
}

func NewGCEIdentityReviewer(opts GCEIdentityReviewerOptions) Reviewer {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	verify := opts.Verify
	if verify == nil {
		verify = defaultGoogleVerify(opts.HTTPClient, opts.JWKSURL, now)
	}
	saName := ServiceAccountLocalPart(opts.ServiceAccountEmail)
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = defaultGCECacheTTL
	}
	maxEntries := opts.CacheMaxEntries
	if maxEntries <= 0 {
		maxEntries = defaultGCECacheMaxItems
	}

	var mu sync.Mutex
	cache := make(map[string]gceCacheEntry)
	var order []string

	reviewUncached := func(ctx context.Context, jwt string) ExtendedReviewResult {
		payload, err := verify(ctx, jwt, opts.Audience)
		if err != nil || payload == nil {
			reason := "gce-unverified"
			switch {
			case errors.Is(err, errGoogleKeyLookup):
				reason = "gce-key-lookup"
			case errors.Is(err, errGoogleAudience):
				reason = "gce-audience"
			case errors.Is(err, errGoogleExpired):
				reason = "gce-expiration"
			}
			return ExtendedReviewResult{rejection: reason}
		}
		iss, _ := payload["iss"].(string)
		if _, ok := googleTokenIssuers[iss]; !ok {
			return ExtendedReviewResult{rejection: "gce-issuer"}
		}
		instance := ComputeInstanceFromPayload(payload, opts.ProjectID, opts.ServiceAccountEmail)
		if instance == nil {
			return ExtendedReviewResult{rejection: "gce-instance-claims"}
		}
		return ExtendedReviewResult{
			ReviewResult: k8sauth.ReviewResult{
				Authenticated: true,
				SAName:        saName,
				Namespace:     opts.Namespace,
				Audiences:     []string{opts.Audience},
				PodName:       instance.InstanceName,
				PodUID:        instance.InstanceID,
			},
			ComputeInstance: instance,
		}
	}

	return func(ctx context.Context, jwt string, revOpts ...ReviewOptions) (ExtendedReviewResult, error) {
		fresh := len(revOpts) > 0 && revOpts[0].Fresh
		sum := sha256.Sum256([]byte(jwt))
		hashKey := hex.EncodeToString(sum[:])

		mu.Lock()
		if !fresh {
			if entry, ok := cache[hashKey]; ok && now().Sub(entry.at) < ttl {
				mu.Unlock()
				return cloneExtendedReview(entry.result), nil
			}
		}
		delete(cache, hashKey)
		mu.Unlock()

		res := reviewUncached(ctx, jwt)
		if res.Authenticated {
			mu.Lock()
			if len(cache) >= maxEntries && len(order) > 0 {
				oldest := order[0]
				order = order[1:]
				delete(cache, oldest)
			}
			cache[hashKey] = gceCacheEntry{result: cloneExtendedReview(res), at: now()}
			order = append(order, hashKey)
			mu.Unlock()
		}
		return res, nil
	}
}

func cloneExtendedReview(in ExtendedReviewResult) ExtendedReviewResult {
	out := in
	if in.Audiences != nil {
		out.Audiences = slices.Clone(in.Audiences)
	}
	if in.ComputeInstance != nil {
		cp := *in.ComputeInstance
		out.ComputeInstance = &cp
	}
	return out
}

func NewKubernetesReviewerAdapter(k *k8sauth.KubernetesTokenReviewer) Reviewer {
	return func(ctx context.Context, jwt string, opts ...ReviewOptions) (ExtendedReviewResult, error) {
		res, err := k.Review(ctx, jwt, opts...)
		if err != nil {
			return ExtendedReviewResult{}, err
		}
		if !res.Authenticated {
			return ExtendedReviewResult{rejection: "kubernetes-unverified"}, nil
		}
		return ExtendedReviewResult{ReviewResult: res}, nil
	}
}

func NewIssuerDispatchingReviewer(k8sReviewer, gceReviewer Reviewer) Reviewer {
	return func(ctx context.Context, jwt string, opts ...ReviewOptions) (ExtendedReviewResult, error) {
		if gceReviewer != nil && IsGoogleIssuedJWT(jwt) {
			return gceReviewer(ctx, jwt, opts...)
		}
		if k8sReviewer == nil {
			return ExtendedReviewResult{}, errors.New("kubernetes token reviewer unavailable")
		}
		return k8sReviewer(ctx, jwt, opts...)
	}
}

func NewRejectGoogleIssuerReviewer(k8sReviewer Reviewer, rejectionReason string) Reviewer {
	return func(ctx context.Context, jwt string, opts ...ReviewOptions) (ExtendedReviewResult, error) {
		if IsGoogleIssuedJWT(jwt) {
			return ExtendedReviewResult{rejection: rejectionReason}, nil
		}
		if k8sReviewer == nil {
			return ExtendedReviewResult{}, errors.New("kubernetes token reviewer unavailable")
		}
		return k8sReviewer(ctx, jwt, opts...)
	}
}

// Use the same issuer policy on every gateway audience except where GCE metadata
// tokens are explicitly disabled for SidecarBroker routes that have a dedicated
// VM-only proof header (computer-home and user-identity/verify).
// Each verifier and its cache belong to one audience, even when the VM identity is the same.
type GatewayIdentityReviewers struct {
	Tenant, Gateway, Sidecar, SidecarCompat, VMHome, VMUserIdentity Reviewer
}

func NewGatewayIdentityReviewers(kube k8sauth.KubernetesTokenReviewerOptions, vm *GCEIdentityReviewerOptions) GatewayIdentityReviewers {
	rejectGCESidecar := RejectGCESidecarBrokerFromEnv(os.Getenv) || (vm != nil && vm.DisableSidecarBroker)
	allowUnmigratedGCE := AllowGCEUnmigratedSidecarRoutesFromEnv(os.Getenv)
	forAudience := func(audience string, disallowGCE bool) Reviewer {
		settings := kube
		settings.Audience = audience
		k := NewKubernetesReviewerAdapter(k8sauth.NewKubernetesTokenReviewer(settings))
		if disallowGCE {
			return NewRejectGoogleIssuerReviewer(k, "gce-sidecar-disabled")
		}
		if vm == nil {
			return k
		}
		g := *vm
		g.Audience = audience
		return NewIssuerDispatchingReviewer(k, NewGCEIdentityReviewer(g))
	}
	// VM-only proofs are never accepted by the general sidecar reviewer.
	vmOnly := func(audience string) Reviewer {
		if vm == nil {
			return nil
		}
		opts := *vm
		opts.Audience = audience
		return NewGCEIdentityReviewer(opts)
	}
	sidecar := forAudience(k8sauth.SidecarBrokerTokenAudience, rejectGCESidecar)
	sidecarCompat := sidecar
	if rejectGCESidecar && allowUnmigratedGCE {
		sidecarCompat = forAudience(k8sauth.SidecarBrokerTokenAudience, false)
	}
	return GatewayIdentityReviewers{
		VMHome:         vmOnly(vmHomeAudience),
		VMUserIdentity: vmOnly(vmUserIdentityAudience),
		Tenant:         forAudience(k8sauth.TenantBindingAudience, false),
		Gateway:        forAudience(k8sauth.GatewayCredentialTokenAudience, false),
		Sidecar:        sidecar,
		SidecarCompat:  sidecarCompat,
	}
}
