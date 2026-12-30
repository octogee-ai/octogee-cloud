package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type computerRequest struct {
	gateway, owner, actor string
	force, archive        bool
	returned              platformstate.UserActivationLease
	releasedBackup        string
}

func handleComputer(deps *ServerDeps, archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, _ := ActorFromRequest(r)
		q := computerRequest{gateway: r.PathValue("id"), owner: r.PathValue("uid"), actor: a.UID, archive: archive}
		raw, e := io.ReadAll(io.LimitReader(r.Body, 4097))
		b := map[string]any{}
		if len(bytes.TrimSpace(raw)) > 0 && (len(raw) > 4096 || json.Unmarshal(raw, &b) != nil || b == nil) {
			writeJSON(w, 400, map[string]any{"error": "invalid VM replacement request"})
			return
		}
		q.force = q.owner != "" && !archive && len(b) == 2 && b["force"] == true && b["acceptBootDataLoss"] == true
		if e != nil || len(b) > 0 && !q.force || q.gateway != "" && !isValidGatewayID(q.gateway) || q.gateway == "" && (!isValidAddressableID(q.owner) || len(q.owner) > 256) {
			writeJSON(w, 400, map[string]any{"error": "invalid VM request or missing boot data loss confirmation"})
			return
		}
		target := map[string]any{"ownerUid": q.owner}
		binding, kind, what, why := "parked-owner", "replace-computer", "replace VM", "admin fleet request"
		if archive {
			kind, what, why = "archive-computer-home", "archive parked VM home", "operator archive request"
		} else if q.gateway != "" {
			target = map[string]any{"gatewayId": q.gateway}
			binding = "gateway"
		} else if q.force {
			target["force"] = true
			why = "operator accepted possible boot data loss for force recovery"
		}
		change := maps.Clone(target)
		change["kind"] = kind
		m := MutationInput{Req: r, What: what, Why: why, Target: target, PreActionStatus: map[string]any{"binding": binding}, Mutation: change, Forced: q.force}
		run := func(dry bool) (map[string]any, error) {
			var id string
			ctx := r.Context()
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.computer.admit", ReadOnly: dry}, func(tx *platformstate.Store) error {
				var err error
				id, err = q.admit(ctx, tx, deps, dry)
				return err
			})
			out := maps.Clone(target)
			out["operationId"] = id
			return out, err
		}
		respondMutationOutcome(w, r, deps.Auditor, m, 202, func() (bool, int, any, error) { _, err := run(true); return false, 0, nil, err }, func(AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := run(false)
			return out, MutationClassification{}, err
		})
	}
}

func computerConflict(msg string) error {
	return &HTTPRefusalError{Status: 409, Body: map[string]any{"error": msg}}
}

func sharedComputerOwner(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) (*platformstate.GatewayAssignment, error) {
	if u.Gateway == nil || !isValidGatewayID(u.Gateway.GatewayID) {
		return nil, computerConflict("User has no valid serving assignment")
	}
	id := u.Gateway.GatewayID
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "shared" {
		return nil, computerConflict("VM recovery requires a Shared assignment")
	}
	a, err := tx.Gateways.GetAssignment(ctx, id, u.UID)
	if err != nil {
		return nil, err
	}
	if a == nil || a.State != "serving" || a.Epoch < 0 || a.UID != u.UID || a.GatewayID != id {
		return nil, computerConflict("VM recovery requires a serving Shared assignment")
	}
	return a, nil
}

// rebuildableOwner refuses, before anything is written, the owner states in
// which the replacement could only fail and leave its fence behind.
func rebuildableOwner(u *platformstate.PlatformUserRecord) error {
	h, f := u.Home, u.Fences
	switch {
	case u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active":
		return computerConflict("User account is not active")
	case f.Migration != nil || f.RestoreFence != nil || f.RuntimeResetPending() || len(h.HomeErasure) > 0:
		return computerConflict("User move, restore, reset or home erasure is unfinished")
	case h.HomeArchive != nil:
		return computerConflict("User home still has an archive")
	case !ValidRebuildDisk(h.HomeDisk):
		return computerConflict("User has no complete home disk record")
	}
	return nil
}

func (q computerRequest) admit(ctx context.Context, tx *platformstate.Store, deps *ServerDeps, dry bool) (string, error) {
	opID := newUUIDLike()
	input := map[string]any{"action": "replace"}
	var instance string
	var fence map[string]any
	var prior *platformstate.OperationRecord
	var archive map[string]any
	var running *platformstate.GatewayRoot
	var stuck []platformstate.OperationRecord
	if q.gateway != "" {
		root, err := tx.Gateways.GetRoot(ctx, q.gateway)
		if err != nil {
			return "", err
		}
		if root == nil {
			return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "gateway not found"}}
		}
		q.owner = ptrStringValue(root.OwnerUID)
		if root.GatewayClass != "isolated" || q.owner == "" || ptrStringValue(root.BuilderSlug) == "" || root.DesiredStatus == "retired" || root.RetirementClaim != nil {
			return "", computerConflict("replacement requires an owned, non-retiring isolated gateway")
		}
		rt, err := tx.FleetRegistry.Get(ctx, q.gateway)
		if err != nil {
			return "", err
		}
		if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || asString(rt.VM["instanceName"]) == "" {
			return "", computerConflict("gateway has no bound VM")
		}
		input["gatewayId"] = q.gateway
	}
	u, err := tx.Users.Get(ctx, q.owner)
	if err != nil {
		return "", err
	}
	if u == nil {
		return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "owner not found"}}
	}
	origin := "operator"
	if q.returned != nil {
		origin = "automatic"
		u.ActivationLease = q.returned
		if q.releasedBackup != "" {
			u.Home.HomeArchive = nil
		}
	}
	input["uid"] = q.owner
	if q.force {
		if err = rebuildableOwner(u); err != nil {
			return "", err
		}
	}
	old := u.Fences.ComputerRecovery
	// A forced request without a detached record names a computer that is
	// still bound to its stopped gateway while Shared serves the owner.
	parked := false
	if q.gateway != "" {
		if u.Gateway == nil || u.Gateway.GatewayID != q.gateway {
			return "", computerConflict("gateway is no longer the owner's current assignment")
		}
	} else {
		input["ownerUid"] = q.owner
		if q.archive {
			input["action"] = "archive"
		}
		if q.force {
			input["force"] = true
		}
		if old != nil {
			if !q.force && !q.archive {
				return "", computerConflict("VM recovery already in progress")
			}
			opID, q.gateway, instance = asString(old["operationId"]), asString(old["gatewayId"]), asString(old["instanceId"])
			if opID == "" || strings.Contains(opID, "/") || !isValidGatewayID(q.gateway) || instance == "" {
				return "", computerConflict("VM recovery fence is malformed")
			}
			prior, err = tx.Journal.GetOperation(ctx, opID)
			if err != nil {
				return "", err
			}
		} else if q.archive {
			q.gateway = asString(u.ActivationLease["targetGatewayId"])
		} else if q.force && u.Home.Computer == nil {
			if q.gateway, instance, err = parkedComputer(ctx, tx, q.owner); err != nil {
				return "", err
			}
			parked = true
		} else {
			c := u.Home.Computer
			q.gateway, instance = asString(c["gatewayId"]), asString(c["instanceId"])
			p, _ := c["checkpoint"].(map[string]any)
			if !isValidGatewayID(q.gateway) || asString(c["instanceName"]) == "" || asString(c["zone"]) == "" || rollbackNumber(c["parkedAt"]) < 0 || p["outcome"] != "fresh" && p["outcome"] != "stale" {
				return "", &HTTPRefusalError{Status: 404, Body: map[string]any{"error": "owner has no parked VM"}}
			}
			if !q.force && p["outcome"] != "fresh" {
				return "", computerConflict("park checkpoint is stale; activate the user and replace through its gateway")
			}
			rt, e := tx.FleetRegistry.Get(ctx, q.gateway)
			if e != nil {
				return "", e
			}
			if rt != nil && rt.VM["instanceName"] == c["instanceName"] {
				return "", computerConflict("VM is still bound to a gateway; replace through that gateway")
			}
		}
		if q.force || q.archive {
			// An owner may be waiting to start. No gateway is theirs yet, and
			// the fence below holds every start until the rebuild is done.
			l := u.ActivationLease
			waiting := q.force && l["status"] == "requested" && l["targetGatewayId"] == nil
			if l != nil && l["status"] != "parked" && l["status"] != "failed" && !waiting {
				return "", computerConflict("User activation is in progress")
			}
			root, e := tx.Gateways.GetRoot(ctx, q.gateway)
			if e != nil {
				return "", e
			}
			if old != nil && q.force && u.Home.Computer == nil && root != nil {
				rt, e := tx.FleetRegistry.Get(ctx, q.gateway)
				if e != nil {
					return "", e
				}
				parked = rt != nil && rt.VM["instanceId"] == instance
			}
			// The controller checks this before every step. Refuse here, so a
			// request that can never finish does not fence the owner.
			if q.force && old == nil && !parked && root != nil && root.RetirementClaim != nil {
				if e := DetachedComputer(ctx, tx, u); errors.Is(e, errNotDetached) {
					return "", computerConflict(e.Error())
				} else if e != nil {
					return "", e
				}
			}
			// A failed update can leave the gateway running with nobody on it.
			if parked && root != nil && root.DesiredStatus == "running" {
				running = root
			}
			if root != nil && (ptrStringValue(root.OwnerUID) != q.owner || root.GatewayClass != "isolated" || root.DesiredStatus != "paused" && root.DesiredStatus != "retired" && running == nil) {
				return "", computerConflict("recovery requires an absent or stopped, owned isolated gateway")
			}
			if parked {
				if root == nil || root.RuntimeRestartFence != nil {
					return "", computerConflict("parked VM's gateway is missing or restarting")
				}
				empty, e := tx.Gateways.IsEmpty(ctx, q.gateway)
				if e != nil {
					return "", e
				}
				if !empty {
					return "", computerConflict("parked VM's gateway still has assigned users")
				}
			}
			a, e := sharedComputerOwner(ctx, tx, u)
			if e != nil {
				return "", e
			}
			if q.archive {
				archive, e = archivePlan(ctx, tx, deps, u, root, a, opID)
				if e != nil {
					return "", e
				}
				instance = asString(archive["instanceId"])
				if q.releasedBackup != "" {
					original, err := tx.Users.Get(ctx, q.owner)
					if err != nil {
						return "", err
					}
					if original == nil || original.Home.HomeArchive["restoredInstanceId"] != instance {
						return "", computerConflict("Restored guest identity changed")
					}
				}
			}
			if instance == "" || old != nil && instance != old["instanceId"] {
				return "", computerConflict("VM recovery requires the parked VM identity")
			}
			input["expectedGatewayId"], input["expectedInstanceId"] = q.gateway, instance
			if q.archive && old != nil && prior == nil {
				return "", computerConflict("Home archive journal is missing")
			}
			if prior != nil {
				authorized := ptrStringValue(prior.Origin) == "operator" || q.archive && ptrStringValue(prior.Origin) == "automatic" && ptrStringValue(prior.CreatedBy) == returnedArchiveActor
				if q.archive && authorized && prior.Kind == "gateway-vm" && reflect.DeepEqual(prior.Input, input) && (prior.Status == "pending" || prior.Status == "running") {
					return opID, nil
				}
				if prior.Status != "failed" || prior.Kind != "gateway-vm" || !authorized || !reflect.DeepEqual(prior.Input, input) {
					return "", computerConflict("VM recovery is already in progress or cannot be retried")
				}
			}
			fence = map[string]any{"operationId": opID, "gatewayId": q.gateway, "instanceId": instance, "sharedGatewayId": a.GatewayID, "assignmentEpoch": a.Epoch}
		}
	}
	active, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return "", err
	}
	for _, op := range active {
		i := op.Input
		if q.releasedBackup != "" && op.ID == q.releasedBackup && op.Status == "running" {
			continue
		}
		if old != nil && q.force && op.Status == "pending" && (i["uid"] == q.owner || i["uid"] == nil && i["ownerUid"] == q.owner) {
			continue
		}
		// A rebuild ends the update of the computer it deletes. The move that
		// waits on such an update is still in flight and refuses below.
		if parked && op.Kind == "prewarm-gateway" && ptrStringValue(op.GatewayID) == q.gateway && i["mode"] == "guest-release" {
			stuck = append(stuck, op)
			continue
		}
		if ptrStringValue(op.GatewayID) == q.gateway || i["gatewayId"] == q.gateway || i["fromGatewayId"] == q.gateway || i["toGatewayId"] == q.gateway || ptrStringValue(op.InputUID) == q.owner || i["uid"] == q.owner || i["ownerUid"] == q.owner {
			return "", computerConflict("VM operation already in flight: " + op.ID)
		}
	}
	if dry {
		return opID, nil
	}
	now := deps.Now().UnixMilli()
	for _, op := range stuck {
		out := map[string]any{}
		maps.Copy(out, op.Output)
		out["prewarmState"] = "superseded"
		if err = tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "error": "superseded by a computer rebuild", "completedAt": now, "lastProgressAt": now, "supersededBy": map[string]any{"kind": "computer-rebuild", "operationId": opID}, "output": out, "nextAttemptAt": platformstate.Clear, "waitingOn": platformstate.Clear}, &platformstate.OperationFence{Revision: op.Revision}); err != nil {
			return "", err
		}
	}
	if running != nil {
		if err = tx.Gateways.PatchRoot(ctx, q.gateway, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": q.actor}, &platformstate.GatewayRootFence{Revision: running.Revision}); err != nil {
			return "", err
		}
	}
	if archive != nil && old == nil {
		if err = tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeArchive": archive}}, &platformstate.UserFence{Revision: u.Revision}); err != nil {
			return "", err
		}
	}
	if fence != nil {
		var expected any = "absent"
		if old != nil {
			expected = old
		}
		if err = tx.Users.SetFence(ctx, u.UID, "computerRecovery", fence, expected); err != nil {
			return "", err
		}
	}
	if prior != nil {
		return opID, tx.Journal.PatchOperation(ctx, opID, map[string]any{"status": "pending", "startedAt": nil, "completedAt": nil, "steps": []any{}, "error": platformstate.Clear, "expireAt": platformstate.Clear, "nextAttemptAt": platformstate.Clear}, &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"failed"}})
	}
	return opID, tx.Journal.CreateOperation(ctx, map[string]any{"id": opID, "kind": "gateway-vm", "status": "pending", "createdBy": q.actor, "origin": origin, "createdAt": now, "startedAt": nil, "completedAt": nil, "steps": []any{}, "gatewayId": q.gateway, "inputUid": q.owner, "input": input})
}

const returnedArchiveActor = "glm-controller-return-home-archive"

// MaybeArchiveReturnedHome runs before any writes in a return transaction.
// A declined archive keeps the guest intact without blocking the return.
// A store failure must roll the entire transition back.
func MaybeArchiveReturnedHome(ctx context.Context, tx *platformstate.Store, deps *ServerDeps, u *platformstate.PlatformUserRecord, next platformstate.UserActivationLease, releasedBackup string) (bool, error) {
	if u == nil || next["status"] != "parked" || next["pendingDemand"] != nil || asString(next["targetGatewayId"]) == "" || u.Fences.ComputerRecovery != nil {
		return false, nil
	}
	if a := u.Home.HomeArchive; a != nil {
		generation, _ := parseJSONNumberInt64(a["generation"])
		expected, _ := parseJSONNumberInt64(next["generation"])
		if releasedBackup == "" || a["phase"] != "restored" || releasedBackup != "release-home-backup-"+asString(a["operationId"]) || a["releaseProvenForActivation"] == nil || a["releaseProvenForActivation"] != next["activationOperationId"] || a["targetGatewayId"] != next["targetGatewayId"] || a["leaseId"] != next["leaseId"] || generation != expected || next["returnOperationId"] != fmt.Sprintf("builder-return-%s-g%d", a["targetGatewayId"], generation) {
			return false, nil
		}
	} else if releasedBackup != "" {
		return false, nil
	}
	q := computerRequest{owner: u.UID, actor: returnedArchiveActor, archive: true, returned: next, releasedBackup: releasedBackup}
	_, err := q.admit(ctx, tx, deps, false)
	var refusal *HTTPRefusalError
	if errors.As(err, &refusal) {
		return false, nil
	}
	return err == nil, err
}
