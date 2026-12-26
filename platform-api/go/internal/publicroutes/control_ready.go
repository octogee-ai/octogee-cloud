package publicroutes

import (
	"context"
	"encoding/json"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"strings"
	"time"
)

// Match core/src/openclaw-control-runtime-ready.ts. Existing sessions on a
// stable release need serving placement. New launches and rolls also need
// recent proof of runtime health and the dashboard bridge protocol.
func ControlServing(ctx context.Context, store UserGatewaysStore, root *platformstate.GatewayRoot, now time.Time, requireFresh bool) (bool, error) {
	if root == nil || root.DesiredStatus != "running" || root.LiveRelease == nil {
		return false, nil
	}
	reg, err := store.GetFleetRegistry(ctx, root.GatewayID)
	if err != nil || reg == nil || reg.GatewayID != root.GatewayID || reg.Lifecycle != "serving" {
		return false, err
	}
	live := *root.LiveRelease
	rolling := live != root.DesiredRelease
	if (rolling || requireFresh) && !dashboardFresh(reg.Heartbeat, now.UnixMilli()) {
		if !rolling && reg.Release == live {
			if reader, ok := store.(interface {
				GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
			}); ok {
				if sleepState, serr := reader.GetGatewaySleepState(ctx, root.GatewayID); serr == nil && sleepState != nil && sleepState.SleepState != platformstate.SleepStateAwake {
					return true, nil
				}
			}
		}
		return false, nil
	}
	if !rolling {
		return reg.Release == live, nil
	}
	if ResolveGatewayClass(root) != "isolated" || live > root.DesiredRelease || root.RetireAfter != nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || (reg.Release != live && reg.Release != root.DesiredRelease) {
		return false, nil
	}
	rel, err := store.GetGatewayRelease(ctx, root.GatewayID, live)
	if err != nil || rel == nil {
		return false, err
	}
	images, _ := rel.Payload["profileImages"].(map[string]any)
	image, exists := images["isolated"]
	if !exists {
		image = images["builder"]
	}
	profile, _ := image.(map[string]any)
	tag, _ := profile["imageTag"].(string)
	ref, _, _ := strings.Cut(tag, "@")
	version, _ := reg.Heartbeat["version"].(string)
	return version != "" && (version == tag || version == ref), nil
}

func controlMillis(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	case string:
		if at, err := time.Parse(time.RFC3339Nano, n); err == nil {
			return at.UnixMilli()
		}
	case map[string]any:
		if n["seconds"] != nil && n["nanoseconds"] != nil {
			return controlMillis(n["seconds"])*1000 + controlMillis(n["nanoseconds"])/1000000
		}
	}
	return 0
}

func dashboardFresh(beat map[string]any, now int64) bool {
	cfg, _ := beat["configStatus"].(map[string]any)
	proto, _ := cfg["dashboardControlProtocol"].(map[string]any)
	if beat["status"] != "ready" || cfg["runtimeReady"] != true || cfg["runtimeHealth"] != "healthy" || cfg["dashboardControlState"] != "ready" || proto["protocol"] != "openclaw-dashboard-bridge" || controlMillis(proto["version"]) != 1 {
		return false
	}
	fresh := func(v any, ttl int64) bool { at := controlMillis(v); return at > 0 && at <= now+5000 && now-at <= ttl }
	return fresh(beat["lastHeartbeatAt"], 60000) && fresh(cfg["runtimeHealthCheckedAt"], 60000) && fresh(cfg["observedAt"], 60000) && fresh(cfg["dashboardControlObservedAt"], 15000)
}

func controlUIReady(ctx context.Context, store UserGatewaysStore, root *platformstate.GatewayRoot) bool {
	ready, err := ControlServing(ctx, store, root, time.Now(), true)
	return err == nil && ready
}

type launchTicket struct {
	ticket    string
	expiresAt int64
	refusal   string
}

// Recheck owner, caller and readiness inside the transaction that issues the
// ticket. Entitlement was read outside the transaction for this owner only.
func issueLaunch(ctx context.Context, store UserGatewaysStore, scope GatewayWorkspaceScope, uid, sizingKey string, now time.Time) (launchTicket, error) {
	var out launchTicket
	issue := func(s UserGatewaysStore) error {
		out = launchTicket{}
		root, err := s.GetGatewayRoot(ctx, scope.GatewayID)
		if err != nil {
			return err
		}
		current, err := WorkspaceScopeFor(ctx, s, root, scope.WorkspaceSlug, true)
		if err != nil {
			return err
		}
		if current == nil || *current != scope {
			out.refusal = "not-found"
			return nil
		}
		access, err := ResolvePrincipalAccess(ctx, s, scope, uid, sizingKey)
		if err != nil {
			return err
		}
		if !access.Dashboard {
			out.refusal = "not-found"
			return s.RecordAccessDenial(ctx, now.UnixMilli(), scope.GatewayID, &uid, access.Reason, map[string]any{"workspaceSlug": scope.WorkspaceSlug, "ownerUid": scope.OwnerUID, "actorUid": uid, "source": "system"})
		}
		if !ControlUIAccessEnabled(root) {
			out.refusal = "capability-disabled"
			return nil
		}
		ready, err := ControlServing(ctx, s, root, now, true)
		if err != nil {
			return err
		}
		if !ready {
			out.refusal = "not-ready"
			return nil
		}
		out.ticket, out.expiresAt, err = MintOpenClawControlTicket(ctx, s, uid, scope.GatewayID, scope.WorkspaceSlug, scope.GatewayID, now)
		return err
	}
	var err error
	if db, ok := store.(*UserGatewayStore); ok {
		err = db.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "builder-gateways.openclaw-ticket"}, func(tx *platformstate.Store) error { return issue(&UserGatewayStore{DB: tx}) })
	} else {
		err = issue(store)
	}
	return out, err
}
