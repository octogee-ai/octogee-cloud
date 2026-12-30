package adminapi

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"maps"
	"net/http"
	"reflect"
	"slices"
)

func (q allocationRequest) prepare(ctx context.Context, deps *ServerDeps, dry bool) (map[string]any, error) {
	ready := map[string]any{"uid": q.uid, "state": "ready", "effects": []any{}}
	conflict := func() (map[string]any, error) { return nil, leaseConflict("home migration authority changed") }
	for range 3 {
		u, err := deps.Store.Users.Get(ctx, q.uid)
		if err != nil {
			return nil, err
		}
		if u == nil || !u.Admitted || u.Gateway == nil {
			return conflict()
		}
		l := u.ActivationLease
		gen, ok := parseJSONNumberInt64(l["generation"])
		if !ok || gen != int64(q.generation) || l["leaseId"] != q.lease {
			return conflict()
		}
		prior := u.Home.HomeMigration
		proof, _ := prior["preparedFor"].(map[string]any)
		generation, verified := parseJSONNumberInt64(proof["generation"])
		prepared := prior["phase"] == "complete" && verified && generation == gen && proof["leaseId"] == q.lease && proof["sizingKey"] == q.key
		if prepared && slices.Contains([]string{"provisioning", "activating", "active", "returning", "parked"}, asString(l["status"])) {
			return ready, nil
		}
		epoch, valid := parseJSONNumberInt64(l["sourceAssignmentEpoch"])
		if !valid || epoch != int64(q.epoch) || l["status"] != "requested" || l["targetGatewayId"] != nil || l["sourceGatewayId"] != q.source || l["entitlementTier"] != q.key || l["sizingTier"] != q.tier || u.Gateway.GatewayID != q.source || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" || u.Fences.ComputerRecovery != nil || u.Fences.Migration != nil || u.Fences.RuntimeResetPending() || u.Fences.RestoreFence != nil || len(u.Home.HomeErasure) > 0 || u.Home.HomeArchive != nil && u.Home.HomeArchive["phase"] != "restored" && u.Home.HomeArchive["phase"] != "archived" && u.Home.HomeArchive["phase"] != "restoring" || prior != nil && prior["phase"] != "complete" {
			return conflict()
		}
		key, err := deps.lookupSizing(ctx, q.uid)
		if err != nil {
			return nil, err
		}
		if key == nil || *key != q.key {
			return conflict()
		}
		profile, err := deps.Store.Config.GetSizingProfile(ctx, q.key)
		if err != nil {
			return nil, err
		}
		computer, _ := profile["computer"].(map[string]any)
		capacity, valid := parseJSONNumberInt64(computer["homeSizeGiB"])
		if !valid || capacity <= 0 || computer["runtime"] != "gce-vm" || profile["sizingTier"] != q.tier || profile["isolation"] != "isolated" {
			return conflict()
		}
		// A pending scheduler retirement ties the home to a specific guest.
		// Planning must run the same read-only custody check as preparation.
		if !prepared && (!dry || u.Fences.PendingNativeSchedulerRetirement != nil) {
			if deps.VerifyHome == nil {
				return nil, leaseConflict("home inventory unavailable")
			}
			if err := deps.VerifyHome(ctx, *u, computer); err != nil {
				return nil, homeRefusal(err, "home requires storage reconciliation before activation")
			}
		}
		err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "builder-home-migration.prepared", ReadOnly: dry}, func(tx *platformstate.Store) error {
			current, err := tx.Users.Get(ctx, q.uid)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != u.Revision {
				return errSizingChanged
			}
			sizing, err := tx.Config.GetSizingProfile(ctx, q.key)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(sizing["computer"], computer) || sizing["sizingTier"] != q.tier || sizing["isolation"] != "isolated" {
				return errSizingChanged
			}
			row, err := tx.Gateways.GetAssignment(ctx, q.source, q.uid)
			if err != nil {
				return err
			}
			if row == nil || row.State != "serving" || row.Slug != ptrStringValue(u.Slug) || row.Epoch != q.epoch {
				return leaseConflict("shared source assignment changed")
			}
			if dry || prepared {
				return nil
			}
			next := map[string]any{"phase": "complete"}
			maps.Copy(next, prior)
			next["preparedFor"] = map[string]any{"leaseId": q.lease, "generation": q.generation, "sizingKey": q.key}
			return tx.Users.Patch(ctx, q.uid, map[string]any{"home": map[string]any{"homeMigration": next}}, &platformstate.UserFence{Revision: u.Revision})
		})
		if !errors.Is(err, errSizingChanged) {
			return ready, err
		}
	}
	return conflict()
}

// ErrRetainedComputerPlanMismatch reports a retained computer whose machine or
// home disk the requested plan cannot reuse. Waiting does not resolve it.
var ErrRetainedComputerPlanMismatch = errors.New("the retained computer does not fit the requested plan")

func homeRefusal(err error, msg string) error {
	if errors.Is(err, ErrRetainedComputerPlanMismatch) {
		return ownedRefusal("retained-computer-plan-mismatch", err.Error())
	}
	return leaseConflict(msg)
}

func handlePrepareHome(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := decodeJSONObjectBody(r)
		gen, ok := parseJSONNumberInt64(body["generation"])
		epoch, valid := parseJSONNumberInt64(body["sourceAssignmentEpoch"])
		q := allocationRequest{uid: r.PathValue("uid"), lease: asString(body["leaseId"]), generation: int(gen), source: asString(body["sourceGatewayId"]), epoch: int(epoch), key: asString(body["sizingKey"]), tier: asString(body["sizingTier"])}
		if err != nil || !ok || gen < 1 || gen > 9007199254740991 || !valid || epoch < 0 || epoch > 9007199254740991 || q.lease == "" || q.source == "" || q.key == "" || !slices.Contains([]string{"s", "m", "l"}, q.tier) || body["parkedGateway"] != nil {
			writeJSON(w, 400, map[string]any{"error": "invalid home preparation request"})
			return
		}
		in := MutationInput{Req: r, What: "prepare user home", Why: "placement automation prepares the user's home before an isolated activation", Target: map[string]any{"uid": q.uid}, PreActionStatus: map[string]any{"leaseId": q.lease, "generation": q.generation, "status": "requested"}, Mutation: map[string]any{"kind": "prepare-user-home", "sizingKey": q.key, "sizingTier": q.tier, "sourceGatewayId": q.source}}
		respondMutationOutcome(w, r, deps.Auditor, in, 200, func() (bool, int, any, error) {
			_, err := q.prepare(r.Context(), deps, true)
			return false, 0, nil, err
		}, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := q.prepare(r.Context(), deps, false)
			return out, MutationClassification{}, err
		})
	}
}
