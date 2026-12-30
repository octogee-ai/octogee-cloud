package brokers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/modelcredential"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (p *PlatformStateByokStore) GetGatewayRoot(ctx context.Context, id string) (*platformstate.GatewayRoot, error) {
	return p.Store.Gateways.GetRoot(ctx, id)
}
func (p *PlatformStateByokStore) GetFleetRegistry(ctx context.Context, id string) (*platformstate.FleetRegistryRecord, error) {
	return p.Store.FleetRegistry.Get(ctx, id)
}
func (p *PlatformStateByokStore) ListOperationsForUID(ctx context.Context, uid, kind string, statuses []string) ([]platformstate.OperationRecord, error) {
	return p.Store.Journal.ListOperationsForUID(ctx, uid, kind, statuses)
}
func (p *PlatformStateByokStore) SubscriptionSummaries(ctx context.Context, uid string) ([]map[string]any, error) {
	return p.Store.Users.SubscriptionSummaries(ctx, uid)
}
func (p *PlatformStateByokStore) WithSubscriptionOwner(ctx context.Context, uid string, wait bool, work func() error) error {
	return p.Store.WithSubscriptionOwner(ctx, uid, wait, work)
}
func (p *PlatformStateByokStore) FindAgentOwner(ctx context.Context, agent string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.FindByAgent(ctx, agent, "")
}

var byokKeyID = regexp.MustCompile(`^byok-([a-z0-9][a-z0-9-]{0,62})-(openai|anthropic|openrouter|grok|minimax|openai-compatible)(?:/([a-zA-Z0-9-]{1,32}))?$`)
var byosubUID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var byosubAgent = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func connectedSubscriptions(ctx context.Context, store ByokBrokerStore, uid string) ([]string, error) {
	rows, err := store.SubscriptionSummaries(ctx, uid)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range []string{"openai", "anthropic", "google"} {
		for _, row := range rows {
			if row["status"] == "connected" && row["provider"] == p {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func unheldRuntime(ctx context.Context, store ByokBrokerStore, b middleware.BoundTenant) bool {
	rt, err := store.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil {
		return false
	}
	if rt == nil {
		return true
	}
	candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
	return candidate["phase"] != "preparing"
}

func configuredFor(ctx context.Context, store ByokBrokerStore, b middleware.BoundTenant, u *platformstate.PlatformUserRecord) bool {
	g, err := store.GetGatewayRoot(ctx, b.GatewayID)
	return err == nil && u.Slug != nil && middleware.ConfiguredCredentialBootstrapAllowed(g, b.GatewayID, b.PodName, *u.Slug, u.UID, b.PodUID)
}
func migratingTo(ctx context.Context, store ByokBrokerStore, uid, id, field string) bool {
	ops, err := store.ListOperationsForUID(ctx, uid, "migrate-user", []string{"running"})
	if err != nil {
		return false
	}
	for _, op := range ops {
		if op.Input["uid"] == uid && op.Input[field] == id {
			return true
		}
	}
	return false
}

func sharedAssignmentCheck(ctx context.Context, store any, bound middleware.BoundTenant, u *platformstate.PlatformUserRecord) (bool, error) {
	if u == nil {
		return false, nil
	}
	if bound.OwnerUID != "" {
		return true, nil
	}
	reader, ok := store.(interface {
		GetAssignment(context.Context, string, string) (*platformstate.GatewayAssignment, error)
	})
	if !ok || reader == nil {
		return false, nil
	}
	a, err := reader.GetAssignment(ctx, bound.GatewayID, u.UID)
	if err != nil {
		return false, err
	}
	if a == nil {
		return false, nil
	}
	return a.State == "serving", nil
}

func sharedAssignmentAllowsBroker(ctx context.Context, store any, bound middleware.BoundTenant, u *platformstate.PlatformUserRecord) bool {
	ok, err := sharedAssignmentCheck(ctx, store, bound, u)
	return err == nil && ok
}

// A Shared replacement reloads its agents before it can become serving.
// Only the receiving pod with both controller records may obtain the
// short-lived model token. Other broker operations still require serving.
func surgeModelReceiver(ctx context.Context, store ByokBrokerStore, b middleware.BoundTenant, u *platformstate.PlatformUserRecord) bool {
	if b.OwnerUID != "" || b.PodUID == "" || b.PodName == "" || u.Gateway == nil || u.Gateway.GatewayID != b.GatewayID || u.Slug == nil || u.OpenClaw.Status != "complete" {
		return false
	}
	owner := "surge-" + b.GatewayID + "-" + b.PodUID
	if u.Fences.Migration["operationId"] != owner || u.Fences.Migration["state"] != "moving" || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil {
		return false
	}
	g, err := store.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || g == nil || g.GatewayID != b.GatewayID || g.GatewayClass != "shared" || (g.DesiredStatus != "running" && g.DesiredStatus != "draining") || g.RuntimeRestartFence != nil || g.RetirementClaim != nil {
		return false
	}
	a, err := store.GetAssignment(ctx, b.GatewayID, u.UID)
	if err != nil || a == nil || a.UID != u.UID || a.Slug != *u.Slug || a.GatewayID != b.GatewayID || a.State != "quiescing" || a.Epoch < 0 || a.UpdatedAt <= 0 || val(a.UpdatedByOperationID) != owner {
		return false
	}
	marker := a.SharedSurgeForwardRecovery
	return marker["operationId"] == owner && marker["receivingPodUid"] == b.PodUID && marker["targetPodUid"] == b.PodUID
}

// A running inbound transfer or a specifically configured bootstrap pod can
// precede the gateway mirror. Outbound overlap is limited to short-lived model tokens.
func credentialOwner(ctx context.Context, store ByokBrokerStore, b middleware.BoundTenant, agent string, allowOutbound bool) (*platformstate.PlatformUserRecord, bool) {
	if !unheldRuntime(ctx, store, b) {
		return nil, false
	}
	u, err := findAssignedUserByAgentID(ctx, store, b.GatewayID, agent)
	if err != nil {
		return nil, false
	}
	assigned := u != nil
	if !assigned {
		u, err = store.FindAgentOwner(ctx, agent)
	}
	if err != nil || !userAllowsInteractive(u) || b.OwnerUID != "" && b.OwnerUID != u.UID {
		return nil, false
	}
	if assigned {
		if sharedAssignmentAllowsBroker(ctx, store, b, u) {
			return u, false
		}
		if allowOutbound && (surgeModelReceiver(ctx, store, b, u) || migratingTo(ctx, store, u.UID, b.GatewayID, "fromGatewayId")) {
			return u, true
		}
		return nil, false
	}
	if migratingTo(ctx, store, u.UID, b.GatewayID, "toGatewayId") || configuredFor(ctx, store, b, u) {
		return u, false
	}
	if allowOutbound && migratingTo(ctx, store, u.UID, b.GatewayID, "fromGatewayId") {
		return u, true
	}
	return nil, false
}

func allowedKeyOwner(ctx context.Context, store ByokBrokerStore, b middleware.BoundTenant, slug string) string {
	g, err := store.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || g == nil || g.GatewayClass != "isolated" || g.DesiredStatus == "retired" || !unheldRuntime(ctx, store, b) {
		return ""
	}
	u, err := store.FindUserBySlug(ctx, slug)
	if err != nil || !userAllowsInteractive(u) || u.Slug == nil || *u.Slug != slug || b.OwnerUID != "" && b.OwnerUID != u.UID || g.OwnerUID != nil && *g.OwnerUID != u.UID {
		return ""
	}
	if u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID {
		return u.UID
	}
	if configuredFor(ctx, store, b, u) && (migratingTo(ctx, store, u.UID, b.GatewayID, "toGatewayId") || u.Gateway == nil && u.OpenClaw.Status != "complete" && g.LiveRelease == nil && g.LatestRelease == 1) {
		return u.UID
	}
	return ""
}

func (d ByokBrokerDeps) apiKey(w http.ResponseWriter, r *http.Request, b middleware.BoundTenant, body map[string]any) {
	id, ok := body["id"].(string)
	if !ok {
		server.WriteError(w, 400, "valid id required")
		return
	}
	m := byokKeyID.FindStringSubmatch(id)
	if m == nil {
		server.WriteError(w, 400, "malformed byok id")
		return
	}
	ctx, slug, version := r.Context(), m[1], m[3]
	uid := allowedKeyOwner(ctx, d.Store, b, slug)
	if uid == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if version == "" {
		version = "latest"
	}
	value, err := d.Secrets.ReadSecret(ctx, "byok-"+slug+"-"+m[2], version)
	if err != nil || value == "" {
		server.WriteError(w, 404, "not_found")
		return
	}
	if allowedKeyOwner(ctx, d.Store, b, slug) != uid {
		server.WriteError(w, 403, "forbidden")
		return
	}
	server.WriteJSON(w, 200, map[string]any{"value": value})
}

func rotationMetadata(provider, raw string) (map[string]any, bool) {
	if len(raw) > 65536 {
		return nil, false
	}
	var v map[string]any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return nil, false
	}
	if provider == "google" {
		return v, len(raw) <= 32768 && modelcredential.GooglePlanError(v) == ""
	}
	tokens, _ := v["tokens"].(map[string]any)
	return v, provider == "openai" && stringValue(tokens["access_token"]) != "" && stringValue(tokens["refresh_token"]) != ""
}

func skipRotation(provider, existing string, incoming map[string]any) bool {
	stored, ok := rotationMetadata(provider, existing)
	if !ok {
		return false
	}
	if provider == "openai" {
		last, e1 := time.Parse(time.RFC3339Nano, stringValue(stored["last_refresh"]))
		next, e2 := time.Parse(time.RFC3339Nano, stringValue(incoming["last_refresh"]))
		return e1 == nil && e2 == nil && !last.Before(next)
	}
	oldExp, newExp := stored["expires"].(float64), incoming["expires"].(float64)
	a := stored["dpop"].(map[string]any)
	b := incoming["dpop"].(map[string]any)
	return oldExp > newExp || oldExp == newExp && stored["access"] == incoming["access"] && stored["refresh"] == incoming["refresh"] && a["nonce"] == b["nonce"]
}

func expiredClaudeSsoCredential(raw string, nowMs int64) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var parsed struct {
		ClaudeAiOauth struct {
			ExpiresAt *float64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal([]byte(trimmed), &parsed) != nil || parsed.ClaudeAiOauth.ExpiresAt == nil {
		return false
	}
	exp := *parsed.ClaudeAiOauth.ExpiresAt
	if math.IsNaN(exp) || math.IsInf(exp, 0) || exp <= 0 {
		return false
	}
	return int64(math.Floor(exp)) <= nowMs
}

func (d ByokBrokerDeps) credentialRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	b, ok := boundGatewayForBroker(w, r, body)
	if !ok {
		return
	}
	if d.Secrets == nil {
		server.WriteError(w, 503, "secret_store_unavailable")
		return
	}
	if r.URL.Path == "/api-key" {
		d.apiKey(w, r, b, body)
		return
	}
	agent := stringValue(body["agentId"])
	if !byosubAgent.MatchString(agent) {
		server.WriteError(w, 400, "valid agentId required")
		return
	}
	rotate := r.URL.Path == "/byosub-cred-syncback"
	p, credential := stringValue(body["provider"]), stringValue(body["credential"])
	var incoming map[string]any
	if rotate {
		if p != "openai" && p != "google" {
			server.WriteError(w, 400, "only openai and google subscription credentials rotate")
			return
		}
		incoming, ok = rotationMetadata(p, credential)
		if !ok {
			server.WriteError(w, 400, "invalid subscription syncback payload")
			return
		}
	}
	ctx := r.Context()
	u, _ := credentialOwner(ctx, d.Store, b, agent, false)
	g, err := d.Store.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || u == nil || !byosubUID.MatchString(u.UID) || g == nil || g.GatewayClass != "isolated" || g.DesiredStatus == "retired" || g.OwnerUID != nil && *g.OwnerUID != u.UID {
		server.WriteError(w, 403, "forbidden")
		return
	}
	nowFn := d.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowMs := nowFn().UnixMilli()
	var out map[string]any
	err = d.Store.WithSubscriptionOwner(ctx, u.UID, true, func() error {
		providers, err := connectedSubscriptions(ctx, d.Store, u.UID)
		if err != nil {
			return err
		}
		if len(providers) == 0 || rotate && !slices.Contains(providers, p) {
			return nil
		}
		var creds []map[string]string
		for _, provider := range providers {
			if rotate && provider != p {
				continue
			}
			name := "byosub-" + u.UID + "-" + provider
			raw, err := d.Secrets.ReadSecret(ctx, name, "latest")
			if err != nil {
				return err
			}
			if !rotate {
				if provider == "anthropic" && expiredClaudeSsoCredential(raw, nowMs) {
					continue
				}
				creds = append(creds, map[string]string{"provider": provider, "secretName": name, "credential": raw})
				continue
			}
			if skipRotation(p, raw, incoming) {
				out = map[string]any{"changed": false, "destroyed": 0}
				return nil
			}
			result, err := d.Secrets.AddSecretVersionKeepingLatest(ctx, name, credential)
			if err != nil || !result.OK {
				return err
			}
			out = map[string]any{"changed": result.Changed, "destroyed": result.Destroyed}
			return nil
		}
		if len(creds) == 0 {
			return nil
		}
		out = map[string]any{"credentials": creds}
		return nil
	})
	if err != nil {
		server.WriteError(w, 503, "credential_store_unavailable")
		return
	}
	if out == nil {
		server.WriteError(w, 404, "not_found")
		return
	}
	server.WriteJSON(w, 200, out)
}

func agentCredentialSecretName(gatewayID, uid, provider, purpose string) string {
	prefix := "agent-model-token"
	if purpose == "embeddings" {
		prefix = "agent-embedding-token-openai"
	} else if provider != "anthropic" {
		prefix += "-" + provider
	}
	return strings.Join([]string{prefix, gatewayID, uid}, "-")
}
