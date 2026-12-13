package broker

import (
	"context"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

const (
	KeySourcePlatform             = "platform"
	KeySourceOwnerModelCredential = "owner_model_credential"
)

type ProviderKey struct {
	APIKey     string
	Source     string
	SecretName string
}

type ResolveProviderKeyInput struct {
	Provider    model.ModelBrokerProvider
	Record      model.ModelBrokerTokenRecord
	BypassCache bool
}

type ProviderKeyResolver interface {
	Resolve(ctx context.Context, input ResolveProviderKeyInput) (*ProviderKey, error)
	Invalidate(gatewayID string, ownerUID *string)
	ClearCache()
}

type cachedProviderKeyEntry struct {
	GatewayID string
	OwnerUID  *string
	Key       ProviderKey
}

type anthropicCredentialResolutionKind string

const (
	credPlatform       anthropicCredentialResolutionKind = "platform"
	credDeny           anthropicCredentialResolutionKind = "deny"
	credOwnerModelCred anthropicCredentialResolutionKind = "owner_model_credential"
)

type anthropicCredentialResolution struct {
	kind       anthropicCredentialResolutionKind
	secretName string
}

func configuredAnthropicModelCredentialResolution(builderSlug *string, cred *model.ModelCredentialRecord) anthropicCredentialResolution {
	if cred == nil || !cred.Active || cred.Provider != "anthropic" || cred.Mode != "api_key" {
		return anthropicCredentialResolution{kind: credPlatform}
	}
	if builderSlug == nil || !slugPattern.MatchString(*builderSlug) {
		return anthropicCredentialResolution{kind: credDeny}
	}
	expected := "byok-" + *builderSlug + "-anthropic"
	if cred.SecretName == expected {
		return anthropicCredentialResolution{kind: credOwnerModelCred, secretName: expected}
	}
	return anthropicCredentialResolution{kind: credDeny}
}

func platformKeyResolution(platformKey string) *ProviderKey {
	trimmed := strings.TrimSpace(platformKey)
	if trimmed == "" {
		return nil
	}
	return &ProviderKey{APIKey: trimmed, Source: KeySourcePlatform}
}

func userAssignedToGateway(user *model.PlatformUserRecord, gatewayID string, slug *string) bool {
	if slug == nil || *slug == "" || user == nil || user.GatewayID == nil || user.Slug == nil {
		return false
	}
	return *user.GatewayID == gatewayID && *user.Slug == *slug
}

func assignedUserOwnsKey(record model.ModelBrokerTokenRecord, user *model.PlatformUserRecord, auth *model.GatewayAuthorization) bool {
	if auth == nil || auth.GatewayClass != "isolated" || auth.OwnerUID == nil || record.OwnerUID == nil {
		return false
	}
	if *auth.OwnerUID != *record.OwnerUID {
		return false
	}
	return userAssignedToGateway(user, record.GatewayID, auth.BuilderSlug)
}

func providerKeyCacheKey(provider model.ModelBrokerProvider, record model.ModelBrokerTokenRecord) string {
	uid := ""
	if record.OwnerUID != nil {
		uid = *record.OwnerUID
	}
	return string(provider) + "\x00" + record.GatewayID + "\x00" + uid + "\x00" + record.TokenHash
}

type DefaultProviderKeyResolver struct {
	store        pgstore.StateReader
	platformKeys map[model.ModelBrokerProvider]string
	readSecret   func(ctx context.Context, name string, version string) (string, error)
	cache        *pgstore.Sha256TtlLruCache[cachedProviderKeyEntry]
	now          func() int64
}

func NewProviderKeyResolver(
	store pgstore.StateReader,
	platformKeys map[model.ModelBrokerProvider]string,
	readSecret func(ctx context.Context, name string, version string) (string, error),
	ttlMs int64,
	maxEntries int,
	now func() int64,
) *DefaultProviderKeyResolver {
	if ttlMs < 0 {
		ttlMs = 30000
	}
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	copied := make(map[model.ModelBrokerProvider]string, len(platformKeys))
	for k, v := range platformKeys {
		copied[k] = v
	}
	return &DefaultProviderKeyResolver{
		store:        store,
		platformKeys: copied,
		readSecret:   readSecret,
		cache:        pgstore.NewSha256TtlLruCache[cachedProviderKeyEntry](ttlMs, maxEntries, now),
		now:          now,
	}
}

func (r *DefaultProviderKeyResolver) Resolve(ctx context.Context, input ResolveProviderKeyInput) (*ProviderKey, error) {
	if input.Provider != model.ProviderAnthropic {
		return platformKeyResolution(r.platformKeys[input.Provider]), nil
	}
	if input.Record.OwnerUID == nil || *input.Record.OwnerUID == "" {
		return platformKeyResolution(r.platformKeys[model.ProviderAnthropic]), nil
	}
	cacheKey := providerKeyCacheKey(input.Provider, input.Record)
	nowMs := r.now()
	if !input.BypassCache {
		if cached, ok := r.cache.Get(cacheKey, nowMs); ok {
			cp := cached.Key
			return &cp, nil
		}
	}
	resolved, err := r.resolveAnthropicUncached(ctx, input.Record)
	if err != nil {
		return nil, err
	}
	if resolved != nil && !input.BypassCache {
		r.cache.Set(cacheKey, cachedProviderKeyEntry{
			GatewayID: input.Record.GatewayID,
			OwnerUID:  input.Record.OwnerUID,
			Key:       *resolved,
		}, nowMs)
	} else if resolved == nil {
		r.cache.Delete(cacheKey)
	}
	return resolved, nil
}

func (r *DefaultProviderKeyResolver) resolveAnthropicUncached(ctx context.Context, record model.ModelBrokerTokenRecord) (*ProviderKey, error) {
	auth, err := r.store.ReadGatewayAuthorization(ctx, record.GatewayID)
	if err != nil {
		return nil, err
	}
	if auth == nil {
		return nil, nil
	}
	if auth.GatewayClass == "shared" {
		return platformKeyResolution(r.platformKeys[model.ProviderAnthropic]), nil
	}
	user, err := r.store.GetUserRecord(ctx, *record.OwnerUID)
	if err != nil {
		return nil, err
	}
	cred, err := r.store.GetModelCredential(ctx, *record.OwnerUID)
	if err != nil {
		return nil, err
	}
	if !assignedUserOwnsKey(record, user, auth) {
		return nil, nil
	}
	res := configuredAnthropicModelCredentialResolution(user.Slug, cred)
	switch res.kind {
	case credDeny:
		return nil, nil
	case credPlatform:
		return platformKeyResolution(r.platformKeys[model.ProviderAnthropic]), nil
	case credOwnerModelCred:
		return r.resolveOwnerSecretKey(ctx, record, res.secretName)
	default:
		return nil, nil
	}
}

func (r *DefaultProviderKeyResolver) resolveOwnerSecretKey(ctx context.Context, record model.ModelBrokerTokenRecord, secretName string) (*ProviderKey, error) {
	if r.readSecret == nil {
		return nil, nil
	}
	rawKey, err := r.readSecret(ctx, secretName, "latest")
	if err != nil {
		return nil, err
	}
	apiKey := strings.TrimSpace(rawKey)
	if apiKey == "" {
		return nil, nil
	}
	currentAuth, err := r.store.ReadGatewayAuthorization(ctx, record.GatewayID)
	if err != nil {
		return nil, err
	}
	currentUser, err := r.store.GetUserRecord(ctx, *record.OwnerUID)
	if err != nil {
		return nil, err
	}
	currentCred, err := r.store.GetModelCredential(ctx, *record.OwnerUID)
	if err != nil {
		return nil, err
	}
	if !assignedUserOwnsKey(record, currentUser, currentAuth) {
		return nil, nil
	}
	res := configuredAnthropicModelCredentialResolution(currentUser.Slug, currentCred)
	if res.kind != credOwnerModelCred || res.secretName != secretName {
		return nil, nil
	}
	return &ProviderKey{
		APIKey:     apiKey,
		Source:     KeySourceOwnerModelCredential,
		SecretName: secretName,
	}, nil
}

func (r *DefaultProviderKeyResolver) Invalidate(gatewayID string, ownerUID *string) {
	r.cache.DeleteWhere(func(entry cachedProviderKeyEntry, _ string) bool {
		if entry.GatewayID != gatewayID {
			return false
		}
		return ownerUID == nil || (entry.OwnerUID != nil && *entry.OwnerUID == *ownerUID)
	})
}

func (r *DefaultProviderKeyResolver) ClearCache() {
	r.cache.Clear()
}
