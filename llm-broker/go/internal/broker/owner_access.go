package broker

import (
	"context"
	"errors"
	"strings"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

var ErrGatewaySleeping = errors.New("gateway_sleeping")

func IsGatewaySleepBlocked(sleepState string) bool {
	return sleepState == "sleeping" || sleepState == "sleeping_prep"
}

type OwnerAccessInput struct {
	GatewayID   string
	OwnerUID    *string
	TraceSource *model.ModelBrokerTokenTraceSource
	SecretName  string
	BypassCache bool
}

type cachedOwnerAccessEntry struct {
	GatewayID string
	OwnerUID  string
}

type OwnerResolver struct {
	state pgstore.StateReader
	cache *pgstore.Sha256TtlLruCache[cachedOwnerAccessEntry]
	now   func() int64
}

func NewOwnerResolver(state pgstore.StateReader, ttlMs int64, maxEntries int, now func() int64) *OwnerResolver {
	if ttlMs < 0 {
		ttlMs = 30000
	}
	if maxEntries <= 0 {
		maxEntries = 10000
	}
	return &OwnerResolver{
		state: state,
		cache: pgstore.NewSha256TtlLruCache[cachedOwnerAccessEntry](ttlMs, maxEntries, now),
		now:   now,
	}
}

func IsSharedAgentTokenInput(traceSource *model.ModelBrokerTokenTraceSource, secretName string) bool {
	if traceSource != nil && *traceSource == model.TraceSourceSharedAgentModelToken {
		return true
	}
	return strings.HasPrefix(secretName, "agent-model-token") || strings.HasPrefix(secretName, "agent-embedding-token")
}

func AccountAllowsInteractiveAccess(user *model.PlatformUserRecord) bool {
	if user == nil {
		return false
	}
	if user.AccountLifecycle == nil || user.AccountLifecycle.Status == "" {
		return true
	}
	return user.AccountLifecycle.Status == "active"
}

func ownerAssignedForToken(user *model.PlatformUserRecord, input OwnerAccessInput) bool {
	if IsSharedAgentTokenInput(input.TraceSource, input.SecretName) {
		return user.GatewayID != nil && *user.GatewayID == input.GatewayID
	}
	return user.GatewayID == nil || *user.GatewayID == input.GatewayID
}

func ownerAccessCacheKey(input OwnerAccessInput) string {
	uid := ""
	if input.OwnerUID != nil {
		uid = *input.OwnerUID
	}
	sharedFlag := "0"
	if IsSharedAgentTokenInput(input.TraceSource, input.SecretName) {
		sharedFlag = "1"
	}
	return input.GatewayID + "\x00" + uid + "\x00" + sharedFlag
}

func (r *OwnerResolver) CheckGatewaySleepState(ctx context.Context, gatewayID string) error {
	if r == nil || r.state == nil || gatewayID == "" {
		return nil
	}
	sleepState, err := r.state.GetGatewaySleepState(ctx, gatewayID)
	if err != nil {
		return err
	}
	if IsGatewaySleepBlocked(sleepState) {
		r.Invalidate(gatewayID, nil)
		return ErrGatewaySleeping
	}
	return nil
}

func (r *OwnerResolver) Resolve(ctx context.Context, input OwnerAccessInput) (string, bool, error) {
	if err := r.CheckGatewaySleepState(ctx, input.GatewayID); err != nil {
		return "", false, err
	}
	key := ownerAccessCacheKey(input)
	nowMs := r.now()
	if !input.BypassCache {
		if cached, ok := r.cache.Get(key, nowMs); ok {
			return cached.OwnerUID, true, nil
		}
	}

	ownerUID := ""
	if input.OwnerUID != nil {
		ownerUID = *input.OwnerUID
	}
	if ownerUID == "" {
		gw, err := r.state.ReadGatewayAuthorization(ctx, input.GatewayID)
		if err != nil {
			return "", false, err
		}
		if gw != nil && gw.OwnerUID != nil {
			ownerUID = *gw.OwnerUID
		}
	}
	if ownerUID == "" {
		r.cache.Delete(key)
		return "", false, nil
	}

	user, err := r.state.GetUserRecord(ctx, ownerUID)
	if err != nil {
		return "", false, err
	}
	allowed := user != nil && AccountAllowsInteractiveAccess(user) && ownerAssignedForToken(user, input)
	if allowed {
		if !input.BypassCache {
			r.cache.Set(key, cachedOwnerAccessEntry{GatewayID: input.GatewayID, OwnerUID: ownerUID}, nowMs)
		}
		return ownerUID, true, nil
	}
	r.cache.Delete(key)
	return "", false, nil
}

func (r *OwnerResolver) Invalidate(gatewayID string, ownerUID *string) {
	r.cache.DeleteWhere(func(entry cachedOwnerAccessEntry, _ string) bool {
		if entry.GatewayID != gatewayID {
			return false
		}
		return ownerUID == nil || entry.OwnerUID == *ownerUID
	})
}

func (r *OwnerResolver) ClearCache() {
	r.cache.Clear()
}
