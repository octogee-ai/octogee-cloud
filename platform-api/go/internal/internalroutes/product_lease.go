package internalroutes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type LeaseStore interface {
	GetUser(context.Context, string) (*platformstate.PlatformUserRecord, error)
	GetGatewayRoot(context.Context, string) (*platformstate.GatewayRoot, error)
	GetAssignment(context.Context, string, string) (*platformstate.GatewayAssignment, error)
	SetActivationLease(context.Context, string, map[string]any, platformstate.ActivationLeaseFence) error
}

var leaseStatuses = []string{"requested", "provisioning", "activating", "active", "returning", "parked", "failed"}
var invalidLease = errors.New("invalid activation request")

func leaseUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func leaseFence(existing, b map[string]any) (platformstate.ActivationLeaseFence, error) {
	f := platformstate.ActivationLeaseFence{HasLeaseID: true, HasGeneration: true}
	raw, ok := b["expectedLeaseId"]
	if !ok {
		raw = existing["leaseId"]
	}
	if raw != nil {
		s, ok := raw.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return f, invalidLease
		}
		f.LeaseID = &s
	}
	raw, ok = b["expectedGeneration"]
	if !ok {
		raw = existing["generation"]
	}
	if raw != nil {
		g := int(agentNumber(raw))
		if g <= 0 || g > math.MaxInt32 {
			return f, invalidLease
		}
		f.Generation = &g
	}
	if raw, ok := b["expectedStatuses"]; ok {
		statuses, ok := raw.([]any)
		if !ok || len(statuses) == 0 {
			return f, invalidLease
		}
		for _, v := range statuses {
			s, _ := v.(string)
			if !slices.Contains(leaseStatuses, s) {
				return f, invalidLease
			}
			f.Statuses = append(f.Statuses, s)
		}
	}
	return f, nil
}
func leaseExtras(b map[string]any) (map[string]any, error) {
	extras := map[string]any{}
	for _, key := range []string{"reason", "sourceGatewayId", "sizingKey"} {
		if _, ok := b[key]; ok {
			s := strings.TrimSpace(bodyString(b, key))
			if s == "" {
				return nil, invalidLease
			}
			extras[key] = s
		}
	}
	if tier, ok := b["sizingTier"]; ok {
		if extras["sizingKey"] == nil || tier != "s" && tier != "m" && tier != "l" {
			return nil, invalidLease
		}
		extras["entitlementTier"], extras["sizingTier"] = extras["sizingKey"], tier
		delete(extras, "sizingKey")
	}
	if v, ok := b["metadata"]; ok {
		if _, ok := v.(map[string]any); !ok {
			return nil, invalidLease
		}
		extras["metadata"] = v
	}
	if v, ok := b["sourceAssignmentEpoch"]; ok {
		n, ok := v.(json.Number)
		if !ok {
			return nil, invalidLease
		}
		epoch, err := n.Int64()
		if err != nil || epoch > 9007199254740991 || epoch < -9007199254740991 {
			return nil, invalidLease
		}
		extras["sourceAssignmentEpoch"] = epoch
	}
	if v, ok := b["targetGatewayId"]; ok {
		if _, ok := v.(string); !ok && v != nil {
			return nil, invalidLease
		}
		extras["targetGatewayId"] = v
	}
	return extras, nil
}
func leaseSnapshot(next map[string]any, user *platformstate.PlatformUserRecord, now int64) {
	meta := agentObject(next["metadata"])
	if next["builderSlug"] == nil && user.Slug != nil {
		next["builderSlug"] = *user.Slug
	}
	for key, from := range map[string]string{"eventKey": "eventKey", "cause": "cause", "requestedBy": "createdBy"} {
		text := strings.TrimSpace(bodyString(meta, from))
		if key == "cause" && text == "" {
			text = bodyString(next, "reason")
		}
		if next[key] == nil && text != "" {
			next[key] = text
		}
	}
	if next["requestedAt"] == nil {
		if next["status"] == "requested" {
			next["requestedAt"] = now
		} else if at := agentNumber(meta["observedAt"]); at > 0 {
			next["requestedAt"] = at
		}
	}
}
func queueReturnDemand(next, extra map[string]any, active any, now int64) error {
	meta := agentObject(extra["metadata"])
	cause := strings.TrimSpace(bodyString(meta, "cause"))
	if cause == "" {
		cause = bodyString(extra, "reason")
	}
	event := strings.TrimSpace(bodyString(meta, "eventKey"))
	if !slices.Contains([]string{"run-start", "chat", "scheduled", "manual"}, cause) || event == "" {
		return invalidLease
	}
	at := now
	if active != nil {
		at = agentNumber(active)
	}
	if raw := meta["observedAt"]; raw != nil {
		if _, ok := raw.(json.Number); !ok {
			return invalidLease
		}
		at = agentNumber(raw)
	}
	if prior := agentObject(next["pendingDemand"]); agentNumber(prior["observedAt"]) > at {
		return nil
	}
	pending := map[string]any{"cause": cause, "eventKey": event, "observedAt": at}
	for _, k := range []string{"sourceGatewayId", "sourceAssignmentEpoch"} {
		if v, ok := extra[k]; ok {
			pending[k] = v
		}
	}
	next["pendingDemand"] = pending
	return nil
}
func requestedLease(ctx context.Context, s LeaseStore, u *platformstate.PlatformUserRecord, b map[string]any, now int64) (map[string]any, error) {
	existing := u.ActivationLease
	extras, err := leaseExtras(b)
	if err != nil {
		return nil, err
	}
	active, ok := b["lastActiveAt"]
	if !ok {
		active = now
	} else if active != nil {
		if _, ok := active.(json.Number); !ok {
			return nil, invalidLease
		}
	}
	id, hasID := b["leaseId"]
	gen, hasGen := b["generation"]
	status, hasStatus := b["status"]
	implicit := !hasID && !hasGen && !hasStatus
	if implicit && existing != nil {
		next := maps.Clone(existing)
		switch existing["status"] {
		case "returning":
			return next, queueReturnDemand(next, extras, active, now)
		case "requested", "provisioning", "activating", "active":
			next["lastActiveAt"] = active
			return next, nil
		case "parked":
			if target := bodyString(existing, "targetGatewayId"); target != "" {
				if u.Gateway == nil || u.Gateway.GatewayID == "" || u.Gateway.GatewayID == target {
					return nil, &platformstate.FenceMismatchError{}
				}
				assignment, err := s.GetAssignment(ctx, u.Gateway.GatewayID, u.UID)
				if err != nil {
					return nil, err
				}
				if assignment == nil || assignment.State != "serving" {
					return nil, &platformstate.FenceMismatchError{}
				}
				id, hasID = leaseUUID(), true
				extras["sourceGatewayId"], extras["sourceAssignmentEpoch"] = u.Gateway.GatewayID, assignment.Epoch
			}
		}
	}
	if !hasID {
		id = existing["leaseId"]
		if id == nil {
			id = leaseUUID()
		}
	}
	leaseID, _ := id.(string)
	leaseID = strings.TrimSpace(leaseID)
	generation := agentNumber(existing["generation"]) + 1
	if hasGen {
		generation = agentNumber(gen)
	}
	if !hasStatus {
		status = "requested"
	}
	st, _ := status.(string)
	if leaseID == "" || generation <= 0 || generation > math.MaxInt32 || !slices.Contains(leaseStatuses, st) {
		return nil, invalidLease
	}
	next := map[string]any{}
	if leaseID == existing["leaseId"] && generation == agentNumber(existing["generation"]) {
		maps.Copy(next, existing)
	}
	maps.Copy(next, extras)
	next["leaseId"], next["generation"], next["status"], next["lastActiveAt"] = leaseID, generation, st, active
	leaseSnapshot(next, u, now)
	return next, nil
}
func registerUserLeaseRoutes(mux *http.ServeMux, d PlatformStateAPIDeps) {
	for _, action := range []string{"activation-lease", "runtime-activity"} {
		mux.HandleFunc("POST /users/{uid}/"+action, func(w http.ResponseWriter, r *http.Request) {
			b, err := server.ReadJSONMap(r)
			uid := r.PathValue("uid")
			if err != nil || !isSafeUID(uid) {
				server.WriteError(w, 400, "invalid_request")
				return
			}
			now := d.millis()
			var response map[string]any
			ctx := r.Context()
			err = d.Store.LeaseTransaction(ctx, func(tx LeaseStore) error {
				u, err := tx.GetUser(ctx, uid)
				if err != nil {
					return err
				}
				if u == nil {
					return &platformstate.MissingRecordError{}
				}
				existing := u.ActivationLease
				if action == "runtime-activity" {
					at := now
					if raw, exists := b["activeAt"]; exists {
						n, ok := raw.(json.Number)
						if !ok {
							return invalidLease
						}
						value, err := n.Float64()
						if err != nil {
							return invalidLease
						}
						at = int64(math.Floor(value))
					}
					old := agentNumber(existing["lastActiveAt"])
					if existing != nil {
						at = max(old, at)
					}
					response = map[string]any{"uid": uid, "recorded": existing != nil, "activeAt": at, "leaseId": existing["leaseId"], "generation": existing["generation"], "status": existing["status"]}
					if existing == nil || at <= old {
						return nil
					}
					fence, err := leaseFence(existing, nil)
					if err != nil {
						return err
					}
					next := maps.Clone(existing)
					next["lastActiveAt"] = at
					if source := strings.TrimSpace(bodyString(b, "source")); source != "" {
						next["lastActivitySource"] = source
					}
					return tx.SetActivationLease(ctx, uid, next, fence)
				}
				fence, err := leaseFence(existing, b)
				if err != nil {
					return err
				}
				if reason := bodyString(b, "reason"); reason == "admin-return" || reason == "admin-terminate" {
					next, adopted, err := adminLeaseIntent(ctx, tx, u, b, &fence, now)
					if err != nil {
						return err
					}
					response = map[string]any{"uid": uid, "lease": next, "adopted": adopted}
					if adopted {
						return nil
					}
					return tx.SetActivationLease(ctx, uid, next, fence)
				}
				next, err := requestedLease(ctx, tx, u, b, now)
				if err != nil {
					return err
				}
				response = map[string]any{"uid": uid, "lease": next}
				return tx.SetActivationLease(ctx, uid, next, fence)
			})
			var missing *platformstate.MissingRecordError
			var conflict *platformstate.FenceMismatchError
			switch {
			case errors.Is(err, invalidLease):
				code := "invalid_activation_lease"
				if action == "runtime-activity" {
					code = "invalid_active_at"
				}
				server.WriteError(w, 400, code)
			case errors.As(err, &missing):
				server.WriteError(w, 404, "not_found")
			case errors.As(err, &conflict):
				server.WriteError(w, 409, "fence_mismatch")
			case err != nil:
				server.WriteError(w, 503, "store_unavailable")
			default:
				server.WriteJSON(w, 200, response)
			}
		})
	}
}
