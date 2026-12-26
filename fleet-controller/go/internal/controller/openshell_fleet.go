package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func fleetHash(fields ...any) string {
	data, _ := json.Marshal(fields)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type fleetIntent struct {
	identity    pool.Command
	claim       pool.Result
	binding     string
	heartbeatAt time.Time
}

const fleetMountTTL = 90 * time.Second

// Preserve the last generation eligible for provider work in platform
// state. Pool rollback must never turn a lost placement into vacancy or
// make a receipt for a previous generation cover a newer admission.
type fleetPin struct {
	Epoch    uint64 `json:"epoch"`
	Identity string `json:"identity"`
}

type fleetEnrollment struct {
	Scope string              `json:"scope"`
	Pins  map[string]fleetPin `json:"pins"`
}

func fleetMarker(current, scope string, intents []fleetIntent) (string, error) {
	state := fleetEnrollment{Scope: scope, Pins: map[string]fleetPin{}}
	if current != "" {
		var old fleetEnrollment
		if json.Unmarshal([]byte(current), &old) != nil || old.Scope != scope || old.Pins == nil {
			return "", errOpenShellCleanupScope
		}
		state = old
	}
	for _, in := range intents {
		key := fleetHash(in.identity.AgentID)
		prior := state.Pins[key]
		p := in.claim.Placement
		if p == nil {
			if prior.Epoch != 0 {
				return "", errFleetWait
			}
			continue
		}
		pin := fleetPin{Epoch: p.Epoch, Identity: fleetHash(p.PlacementID, p.WorkerID, p.Realm, p.FleetBinding, p.GatewayID, p.ReservedAt)}
		if p.Epoch < prior.Epoch || p.Epoch == prior.Epoch && pin != prior {
			return "", errFleetWait
		}
		if p.Epoch > prior.Epoch {
			switch p.Phase {
			case "held":
				if in.binding != "" {
					state.Pins[key] = pin
				}
			case "fenced", "verified":
				// An unadmitted hold may have expired while fleet was down.
				// Its absence still requires a verifier, checked by the caller.
			default:
				return "", errFleetWait
			}
		}
	}
	data, err := json.Marshal(state)
	return string(data), err
}

// Invalidate outstanding reserve requests BEFORE reading authoritative
// assignments. An old leader cannot recreate a workspace after an absence
// check. The claim and a concurrent reserve serialize in the pool database.
func (f *fleetPool) claim(ctx context.Context, o fleetOwner) ([]fleetIntent, string, error) {
	var intents []fleetIntent
	var scopes []string
	for _, id := range migration.DeriveUserOpenShellAgentIDs(o.Slug, o.Projects) {
		c := pool.Command{Op: "claim", TenantID: o.TenantID, BuilderID: fleetHash(o.UID), AgentID: id}
		r, err := f.command(ctx, c)
		if err != nil || r.FleetClaim == "" || r.FleetScope == "" || r.FleetVacant != (r.Placement == nil) {
			return nil, "", errFleetWait
		}
		if p := r.Placement; p != nil && (p.AgentID != id || p.WorkspaceName != pool.WorkspaceName(id) || p.BuilderID != c.BuilderID || p.TenantID != o.TenantID || p.FleetBinding == "" || p.Epoch == 0 || p.PlacementID == "") {
			return nil, "", errOpenShellCleanupScope
		}
		scopes = append(scopes, fleetHash(c, r.FleetScope))
		intents = append(intents, fleetIntent{identity: c, claim: r})
	}
	return intents, fleetHash(scopes), nil
}

func (d *deploymentReconciler) fleetTick(ctx context.Context) error {
	var failure error
	for _, o := range d.fleet.Owners {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.reconcileFleetOwner(ctx, o); err != nil {
			failure = errFleetWait
		}
	}
	return failure
}

func (d *deploymentReconciler) reconcileFleetOwner(ctx context.Context, o fleetOwner) error {
	// A claim permanently binds even a vacant workspace. Reject mistaken
	// owners before touching the pool, then reread eligibility after claiming.
	owner, err := d.store.Users.Get(ctx, o.UID)
	if err != nil || owner == nil || value(owner.Slug) != o.Slug || (owner.OpenShellFleetScope == "" && (!owner.Admitted || d.fleet.Drain)) {
		return err
	}
	intents, scope, err := d.fleet.claim(ctx, o)
	if err != nil {
		return err
	}
	// A durable marker survives controller restarts or accidental removal of
	// the opt-in. Never hold a platform transaction during HTTP requests.
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.openshell-fleet"}, func(tx *platformstate.Store) error {
		for i := range intents {
			intents[i].binding = ""
			intents[i].heartbeatAt = time.Time{}
			intents[i].identity.GatewayID = ""
		}
		u, err := tx.Users.Get(ctx, o.UID)
		if err != nil {
			return err
		}
		if u == nil || value(u.Slug) != o.Slug {
			return errOpenShellCleanupScope
		}
		if !d.fleet.Drain && u.Gateway != nil && u.Admitted && u.OpenClaw.Status == "complete" &&
			(u.AccountLifecycle == nil || u.AccountLifecycle.Status == "active" && u.AccountLifecycle.DeletionID == "") &&
			u.Fences.Migration == nil && u.Fences.ComputerRecovery == nil && u.Fences.RestoreFence == nil && !u.Fences.RuntimeResetPending() {
			if err := readFleetAssignment(ctx, tx, o, u.Gateway.GatewayID, d.now(), intents); err != nil {
				return err
			}
		}
		marker, err := fleetMarker(u.OpenShellFleetScope, scope, intents)
		if err != nil {
			return err
		}
		for _, intent := range intents {
			if intent.binding != "" && marker != u.OpenShellFleetScope {
				return tx.Users.ChangeFleetEnrollment(ctx, o.UID, u.OpenShellFleetScope, marker)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var failure error
	for _, in := range intents {
		if err := d.fleet.drive(ctx, in, d.now()); err != nil {
			failure = err
		}
	}
	return failure
}

func readFleetAssignment(ctx context.Context, tx *platformstate.Store, o fleetOwner, id string, now time.Time, intents []fleetIntent) error {
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, o.UID)
	if err != nil || len(rows) != 1 {
		return err
	}
	row := rows[0]
	if row.Slug != o.Slug || row.GatewayID != id || row.State != "serving" || row.Epoch < 0 || row.SharedSurgeForwardRecovery != nil {
		return nil
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil || root == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return err
	}
	sleep, err := tx.SleepState.Get(ctx, id)
	if err != nil {
		return err
	}
	var epoch, lastWake int64
	if sleep != nil {
		if sleep.SleepState != platformstate.SleepStateAwake || sleep.TransitionOwner != nil {
			return nil
		}
		epoch = sleep.SleepEpoch
		if sleep.LastWokeAt != nil {
			lastWake = *sleep.LastWokeAt
		}
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil || rt == nil || rt.Lifecycle != "serving" || rt.RetiredAt != nil || rt.Release != root.DesiredRelease || rt.Heartbeat["status"] != "ready" {
		return err
	}
	at := number(rt.Heartbeat["lastHeartbeatAt"])
	mounted, _ := rt.Heartbeat["mountedCustomers"].([]any)
	// Accept bounded controller clock skew. A larger discrepancy is an
	// uncertain observation and cannot establish a new lease or a departure.
	if at > now.Add(2*time.Second).UnixMilli() {
		return errFleetWait
	}
	if at < max(lastWake, row.CreatedAt) || now.UnixMilli()-at > fleetMountTTL.Milliseconds() || !slices.Contains(mounted, any(o.Slug)) {
		return nil
	}
	if proc := nestedMap(rt.Heartbeat, "openclawProcess"); proc != nil && proc["state"] != "serving" {
		return nil
	}
	stores, err := tx.AgentStores.List(ctx, o.UID)
	if err != nil {
		return err
	}
intentLoop:
	for i, in := range intents {
		for _, s := range stores {
			if s.Kind != "agent" || s.AgentID != in.identity.AgentID || value(s.GatewayID) != id || s.AssignmentEpoch == nil || *s.AssignmentEpoch != row.Epoch {
				continue
			}
			for _, name := range o.Projects {
				if in.identity.AgentID != "octogee-"+o.Slug+"-proj-"+name+"-coach" {
					continue
				}
				project, err := tx.Workspaces.GetProject(ctx, o.Slug, name)
				if err != nil {
					return err
				}
				if project == nil || project.OwnerUID != o.UID || !project.Active() || migration.ArchivedProject(*project) || project.Agent == nil || project.Agent["enabled"] == false {
					continue intentLoop
				}
			}
			intents[i].heartbeatAt = time.UnixMilli(at)
			intents[i].identity.GatewayID = id
			intents[i].binding = fleetHash(id, row.CreatedAt, row.Epoch, epoch, s.StoreID, s.Generation)
		}
	}
	return nil
}

// Reconciliation never verifies cleanup. Only the pool's independent
// verifier can return capacity and permit a subsequent epoch.
func (f *fleetPool) drive(ctx context.Context, in fleetIntent, now time.Time) error {
	// A previous agent's HTTP request can outlive this mount observation.
	// Withdraw stale demand even if it was fresh when the transaction ran.
	if in.binding != "" {
		if in.heartbeatAt.After(now.Add(2 * time.Second)) {
			return errFleetWait
		}
		if now.After(in.heartbeatAt.Add(fleetMountTTL)) {
			in.binding = ""
		}
	}
	c, p := in.identity, in.claim.Placement
	c.FleetClaim = in.claim.FleetClaim
	epoch := uint64(1)
	if p != nil {
		switch p.Phase {
		case "verified":
			if !verifiedFleetPlacement(p) {
				return errFleetWait
			}
			epoch = p.Epoch + 1
		case "held", "reserved", "active":
			c.WorkerID, c.Realm, c.GatewayID, c.Epoch, c.PlacementID, c.FleetBinding = p.WorkerID, p.Realm, p.GatewayID, p.Epoch, p.PlacementID, p.FleetBinding
			if in.binding == "" || in.binding != p.FleetBinding || in.identity.GatewayID != p.GatewayID || p.Resources != f.Resources || p.Region != f.Region || !p.ExpiresAt.After(now) {
				c.Op = "release"
			} else if p.Phase == "held" {
				c.Op = "admit"
			} else {
				if p.Phase == "reserved" || p.ExpiresAt.Sub(now) > 80*time.Second {
					return nil
				}
				c.Op, c.ExpiresAt, c.WorkspaceID = "renew", p.ExpiresAt, p.WorkspaceID
			}
			_, err := f.command(ctx, c)
			return err
		case "fenced":
			return nil
		default:
			return errFleetWait
		}
	}
	if in.binding == "" {
		return nil
	}
	c.Op, c.FleetBinding = "reserve", in.binding
	c.PlacementID = "fleet-" + fleetHash(c.AgentID, epoch, in.binding)[:48]
	c.Region, c.Epoch, c.Resources = f.Region, epoch, f.Resources
	_, err := f.command(ctx, c)
	return err
}

func verifiedFleetPlacement(p *pool.Placement) bool {
	r := p.Receipt
	return p.Phase == "verified" && r != nil && r.ID != "" && r.PlacementID == p.PlacementID && r.Epoch == p.Epoch && r.WorkerID == p.WorkerID && r.Realm == p.Realm && r.WorkspaceID == p.WorkspaceID && r.WorkspaceName == p.WorkspaceName && r.RemovalGeneration == p.RemovalGeneration && r.Absent && r.Quiesced && r.AdminScope && r.Complete && !p.FencedAt.IsZero() && !r.VerifiedAt.IsZero() && !r.VerifiedAt.Before(p.FencedAt)
}

func (d *deploymentReconciler) fleetErasure(ctx context.Context, c userCleanup, marker string) error {
	if d.fleet == nil {
		return errFleetWait
	}
	if _, err := cleanupAgentIDs(c); err != nil {
		return err
	}
	for _, o := range d.fleet.Owners {
		if o.UID != c.UID || o.Slug != c.Slug {
			continue
		}
		intents, scope, err := d.fleet.claim(ctx, o)
		if err != nil {
			return err
		}
		if _, err := fleetMarker(marker, scope, intents); err != nil {
			return err
		}
		var pending bool
		for _, in := range intents {
			if p := in.claim.Placement; p != nil && !verifiedFleetPlacement(p) {
				pending = true
				if err := d.fleet.drive(ctx, in, d.now()); err != nil {
					return err
				}
			}
		}
		if pending {
			return errFleetWait
		}
		return nil
	}
	return errFleetWait
}

func (d *deploymentReconciler) checkFleetErasure(ctx context.Context, j *platformstate.UserDeletionJob) (string, error) {
	u, err := d.store.Users.Get(ctx, value(j.UID))
	if err != nil || u == nil || u.OpenShellFleetScope == "" {
		return "", err
	}
	if u.AccountLifecycle == nil || u.AccountLifecycle.DeletionID != j.DeletionID || u.Gateway != nil || value(u.Slug) != value(j.Slug) || (u.AccountLifecycle.Status != "erasing" && u.AccountLifecycle.Status != "deletion_scheduled") {
		return "", errDeletionChanged
	}
	c, err := readCleanup(*j)
	if err != nil {
		return "", err
	}
	return u.OpenShellFleetScope, d.fleetErasure(ctx, c, u.OpenShellFleetScope)
}
