package broker

import (
	"context"
	"fmt"
	"math"
	"strconv"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func ParseOptionalLimitNumber(raw string) *float64 {
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return nil
	}
	return &v
}

func EnvDefaultModelBrokerLimits(getenv func(string) string) model.ModelBrokerTokenLimits {
	return model.ModelBrokerTokenLimits{
		SpendWindowUsd:    ParseOptionalLimitNumber(getenv("MODEL_BROKER_SPEND_WINDOW_USD")),
		SpendWeekUsd:      ParseOptionalLimitNumber(getenv("MODEL_BROKER_SPEND_WEEK_USD")),
		RequestsPerMinute: ParseOptionalLimitNumber(getenv("MODEL_BROKER_REQUESTS_PER_MINUTE")),
	}
}

type OwnerGrantReader interface {
	GetOwnerGrant(ctx context.Context, ownerUID string) (*model.StoredOwnerGrant, error)
}

type GrantResolverInput struct {
	GatewayID          string
	OwnerUID           *string
	RequireStoredGrant bool
	NowMs              int64
}

type CachedGrantEntry struct {
	GatewayID string
	OwnerUID  *string
	Grant     model.OwnerModelBrokerGrant
}

type CachedOwnerGrantResolver struct {
	state       pgstore.StateReader
	ownerGrants OwnerGrantReader
	rails       ModelBrokerRailRegistry
	defaults    model.ModelBrokerTokenLimits
	cache       *pgstore.Sha256TtlLruCache[CachedGrantEntry]
	log         func(msg string, fields map[string]any)
}

func NewCachedOwnerGrantResolver(
	state pgstore.StateReader,
	ownerGrants OwnerGrantReader,
	rails ModelBrokerRailRegistry,
	defaults model.ModelBrokerTokenLimits,
	ttlMs int64,
	maxEntries int,
	now func() int64,
	log func(msg string, fields map[string]any),
) *CachedOwnerGrantResolver {
	if ttlMs <= 0 {
		ttlMs = 30000
	}
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	return &CachedOwnerGrantResolver{
		state:       state,
		ownerGrants: ownerGrants,
		rails:       rails,
		defaults:    defaults,
		cache:       pgstore.NewSha256TtlLruCache[CachedGrantEntry](ttlMs, maxEntries, now),
		log:         log,
	}
}

func grantCacheKey(gatewayID string, ownerUID *string) string {
	uid := ""
	if ownerUID != nil {
		uid = *ownerUID
	}
	return gatewayID + "\x00" + uid
}

func cachedGrantBudgetIsFresh(grant model.OwnerModelBrokerGrant, nowMs int64) bool {
	b := grant.FundedBudget
	if b == nil {
		return true
	}
	if nowMs >= b.ExpiresAtMs {
		return false
	}
	if len(b.UnlockSchedule) > 0 {
		return true
	}
	return b.NextCapIncreaseAtMs == nil || nowMs < *b.NextCapIncreaseAtMs
}

func mergeLimits(base model.ModelBrokerTokenLimits, overrides *model.ModelBrokerTokenLimits) model.ModelBrokerTokenLimits {
	out := base
	if overrides == nil {
		return model.NormalizeTokenLimits(&out)
	}
	if overrides.SpendWindowUsd != nil {
		out.SpendWindowUsd = overrides.SpendWindowUsd
	}
	if overrides.SpendWeekUsd != nil {
		out.SpendWeekUsd = overrides.SpendWeekUsd
	}
	if overrides.RequestsPerMinute != nil {
		out.RequestsPerMinute = overrides.RequestsPerMinute
	}
	return model.NormalizeTokenLimits(&out)
}

func tighterLimit(owner *float64, gateway *float64) *float64 {
	if gateway == nil {
		return owner
	}
	if owner == nil {
		v := *gateway
		return &v
	}
	v := math.Min(*owner, *gateway)
	return &v
}

func storedGrantLimits(limits model.ModelBrokerTokenLimits, overrides *model.ModelBrokerTokenLimits, requireStoredGrant bool) model.ModelBrokerTokenLimits {
	if !requireStoredGrant {
		return mergeLimits(limits, overrides)
	}
	owner := model.NormalizeTokenLimits(&limits)
	if overrides == nil {
		return owner
	}
	return model.ModelBrokerTokenLimits{
		SpendWindowUsd:    tighterLimit(owner.SpendWindowUsd, overrides.SpendWindowUsd),
		SpendWeekUsd:      tighterLimit(owner.SpendWeekUsd, overrides.SpendWeekUsd),
		RequestsPerMinute: tighterLimit(owner.RequestsPerMinute, overrides.RequestsPerMinute),
	}
}

func applyStoredOwnerGrant(stored model.OwnerModelBrokerGrant, overrides *model.ModelBrokerTokenLimits, requireStoredGrant bool) model.OwnerModelBrokerGrant {
	return model.OwnerModelBrokerGrant{
		Limits: storedGrantLimits(stored.Limits, overrides, requireStoredGrant),
		Policy: model.ModelBrokerTokenPolicy{
			FreeTier:      stored.Policy.FreeTier,
			HouseFallback: stored.Policy.HouseFallback,
		},
		Rail:               stored.Rail,
		FundedBudget:       stored.FundedBudget,
		PriceMultiplier:    stored.PriceMultiplier,
		WebPriceMultiplier: stored.WebPriceMultiplier,
	}
}

func (r *CachedOwnerGrantResolver) ResolveUncached(ctx context.Context, input GrantResolverInput, auth *model.GatewayAuthorization) (model.OwnerModelBrokerGrant, error) {
	if auth == nil {
		var err error
		auth, err = r.state.ReadGatewayAuthorization(ctx, input.GatewayID)
		if err != nil {
			return model.OwnerModelBrokerGrant{}, err
		}
		if auth == nil {
			return model.OwnerModelBrokerGrant{}, fmt.Errorf("durable root config unavailable for gateways/%s", input.GatewayID)
		}
	}
	if input.OwnerUID != nil && *input.OwnerUID != "" && r.ownerGrants != nil {
		stored, err := r.ownerGrants.GetOwnerGrant(ctx, *input.OwnerUID)
		if err != nil {
			return model.OwnerModelBrokerGrant{}, err
		}
		if stored != nil {
			return applyStoredOwnerGrant(stored.Grant, auth.ModelBrokerLimits, input.RequireStoredGrant), nil
		}
	}
	if input.OwnerUID != nil && *input.OwnerUID != "" && input.RequireStoredGrant {
		return model.OwnerModelBrokerGrant{}, &model.MissingOwnerModelBrokerGrantError{}
	}
	limits := mergeLimits(r.defaults, auth.ModelBrokerLimits)
	return model.OwnerModelBrokerGrant{
		Limits: limits,
		Policy: model.ModelBrokerTokenPolicy{FreeTier: false, HouseFallback: true},
		Rail:   r.rails.DefaultRailID,
	}, nil
}

func (r *CachedOwnerGrantResolver) Resolve(ctx context.Context, input GrantResolverInput) (model.OwnerModelBrokerGrant, error) {
	if input.RequireStoredGrant {
		return r.ResolveUncached(ctx, input, nil)
	}
	key := grantCacheKey(input.GatewayID, input.OwnerUID)
	if cached, ok := r.cache.Get(key, input.NowMs); ok && cachedGrantBudgetIsFresh(cached.Grant, input.NowMs) {
		return cached.Grant, nil
	} else if ok {
		r.cache.Delete(key)
	}
	auth, err := r.state.ReadGatewayAuthorization(ctx, input.GatewayID)
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	if auth == nil {
		return model.OwnerModelBrokerGrant{}, fmt.Errorf("durable root config unavailable for gateways/%s", input.GatewayID)
	}
	grant, err := r.ResolveUncached(ctx, input, auth)
	if err != nil {
		return model.OwnerModelBrokerGrant{}, err
	}
	r.cache.Set(key, CachedGrantEntry{GatewayID: input.GatewayID, OwnerUID: input.OwnerUID, Grant: grant}, input.NowMs)
	if r.log != nil {
		fields := map[string]any{
			"gatewayId":         input.GatewayID,
			"ownerUid":          input.OwnerUID,
			"spendWindowUsd":    grant.Limits.SpendWindowUsd,
			"spendWeekUsd":      grant.Limits.SpendWeekUsd,
			"requestsPerMinute": grant.Limits.RequestsPerMinute,
			"freeTier":          grant.Policy.FreeTier,
			"rail":              grant.Rail,
		}
		if grant.FundedBudget != nil {
			for k, v := range grant.FundedBudget.LogFields {
				fields[k] = v
			}
		}
		r.log("llm-broker grant resolved", fields)
	}
	return grant, nil
}

func (r *CachedOwnerGrantResolver) Invalidate(gatewayID string, ownerUID *string) {
	if ownerUID != nil {
		r.cache.Delete(grantCacheKey(gatewayID, ownerUID))
		return
	}
	r.cache.DeleteWhere(func(entry CachedGrantEntry, _ string) bool {
		return entry.GatewayID == gatewayID
	})
}

func (r *CachedOwnerGrantResolver) InvalidateOwner(ownerUID string) {
	r.cache.DeleteWhere(func(entry CachedGrantEntry, _ string) bool {
		return entry.OwnerUID != nil && *entry.OwnerUID == ownerUID
	})
}

func (r *CachedOwnerGrantResolver) Clear() {
	r.cache.Clear()
}
