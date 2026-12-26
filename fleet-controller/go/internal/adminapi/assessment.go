package adminapi

import (
	"context"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// SharedInstallationStatus keeps unavailable evidence separate from verified drift.
type SharedInstallationStatus uint8

const (
	SharedInstallationUnknown SharedInstallationStatus = iota
	SharedInstallationVerified
	SharedInstallationDrifted
	SharedInstallationChartDrifted
)

type releaseDecision struct {
	State  string `json:"state"`
	Action string `json:"action"`
	Reason string `json:"reason"`
	Since  int64  `json:"since,omitempty"`
}

func observe(state, reason string) releaseDecision {
	return releaseDecision{State: state, Action: "none", Reason: reason}
}
func blocked(reason string) releaseDecision { return observe("blocked", reason) }
func activeDecision(op platformstate.OperationRecord, target *ResolvedGatewayRelease) releaseDecision {
	d := observe("deferred", "Another operation holds the owner or gateway")
	d.Since = op.CreatedAt
	if op.Kind != "prewarm-gateway" && op.Kind != "rollout" && op.Input["environmentBuilderRollout"] != true {
		return d
	}
	if sha := asString(op.Input["sourceSha"]); sha != "" && sha != target.SourceSHA {
		d.State, d.Reason = "superseded", "Previous release operation is still active"
	} else if op.Status == "running" {
		d.State, d.Reason = "upgrading", "Release operation is running"
		if op.StartedAt != nil {
			d.Since = *op.StartedAt
		}
	} else {
		d.State, d.Reason = "queued", "Release operation is waiting to start"
	}
	return d
}
func releaseSummary(root platformstate.GatewayRoot, latest map[string]any, latestHash, liveHash any) map[string]any {
	edge, _ := latest["gatewayEdgeImage"].(map[string]any)
	var builderTag any
	if latest["profileImages"] != nil {
		builderTag = isolatedImage(latest)["imageTag"]
	}
	return map[string]any{"latestRelease": root.LatestRelease, "liveRelease": root.LiveRelease, "latestPayloadHash": latestHash, "livePayloadHash": liveHash, "imageTag": latest["imageTag"], "builderImageTag": builderTag, "gatewayEdgeImageTag": edge["imageTag"], "openclawSourceSha": latest["openclawSourceSha"]}
}
func (s *fleetSnapshot) verified(root platformstate.GatewayRoot, release int) *platformstate.GatewayRelease {
	row, found := s.releases[root.GatewayID][release]
	if !found || row.GatewayID != root.GatewayID || row.Release != release || row.Payload == nil || asString(row.Payload["imageTag"]) == "" || row.PayloadHash != helm.CanonicalFingerprint(row.Payload) {
		return nil
	}
	return &row
}
func (s *fleetSnapshot) publishReleases(ctx context.Context, deps *ServerDeps) {
	var platform any
	if deps.PlatformArtifact != nil {
		platform = helm.CanonicalFingerprint(deps.PlatformArtifact)
	}
	summaries := map[string]any{}
	hashes := map[string]any{}
	current := []string{}
	for _, root := range s.roots {
		if root.DesiredStatus == "retired" {
			continue
		}
		id := root.GatewayID
		var latestHash, liveHash any
		var payload map[string]any
		latest := s.verified(root, root.LatestRelease)
		if latest != nil {
			payload, latestHash = latest.Payload, latest.PayloadHash
		}
		if root.LiveRelease != nil {
			if live := s.verified(root, *root.LiveRelease); live != nil {
				liveHash = live.PayloadHash
			}
		}
		summary := releaseSummary(root, payload, latestHash, liveHash)
		summaries[id] = summary
		if !sharedMember(&root) {
			continue
		}
		hashes[id] = latestHash
		if latest == nil {
			continue
		}
		if latestHash == platform {
			current = append(current, id)
		}
		if deps.InstalledSharedRelease != nil {
			switch deps.InstalledSharedRelease(ctx, root, *latest) {
			case SharedInstallationVerified:
				summary["installedPayloadHash"] = latestHash
			case SharedInstallationDrifted:
				summary["installedPayloadHash"] = nil
			case SharedInstallationChartDrifted:
				// The scaler reads ordinary Fleet state, then compares the pinned
				// policy target itself. Keep unknown observations absent and leave
				// the platform bootstrap (no target) selection unchanged.
				if s.target == nil && s.canPlanSharedChartReplacement(root, payload) {
					summary["installedPayloadHash"] = nil
				} else if s.target != nil && s.decisions[id].State == "current" && latestHash == s.target.PayloadHash {
					summary["installedPayloadHash"] = nil
					s.decisions[id] = observe("pending", "Shared chart replacement required")
				}
			}
		}
		installed, known := summary["installedPayloadHash"]
		if s.target != nil && s.decisions[id].State == "current" && (known || root.DesiredStatus == "running") && installed != s.target.PayloadHash {
			s.decisions[id] = blocked("Shared installation is unverified or differs from the target")
		}
	}
	s.body["gatewayReleases"], s.body["platformArtifactHash"] = summaries, platform
	s.body["latestReleasePayloadHashes"], s.body["platformCurrentSharedGatewayIds"] = hashes, current
	if s.target != nil {
		s.body["gatewayReleaseAssessment"] = map[string]any{"sourceSha": s.target.SourceSHA, "payloadHash": s.target.PayloadHash, "gateways": s.decisions}
	}
}

type releaseWork struct {
	byGateway, byOwner                     map[string]platformstate.OperationRecord
	serving                                map[string][]platformstate.GatewayAssignment
	assigned, shared, replacing, resumable map[string]bool
}

func (s *fleetSnapshot) assess(ctx context.Context, tx *platformstate.Store) error {
	w := releaseWork{resumable: map[string]bool{}, byGateway: map[string]platformstate.OperationRecord{}, byOwner: map[string]platformstate.OperationRecord{}, serving: map[string][]platformstate.GatewayAssignment{}, assigned: map[string]bool{}, shared: map[string]bool{}, replacing: map[string]bool{}}
	for _, op := range s.operations {
		for _, id := range []string{ptrStringValue(op.GatewayID), asString(op.Input["gatewayId"]), asString(op.Input["fromGatewayId"]), asString(op.Input["toGatewayId"]), asString(op.Input["expectedGatewayId"])} {
			if id != "" {
				w.byGateway[id] = op
			}
		}
		for _, uid := range []string{ptrStringValue(op.InputUID), asString(op.Input["uid"]), asString(op.Input["ownerUid"])} {
			if uid != "" {
				w.byOwner[uid] = op
			}
		}
	}
	for _, row := range s.assignments {
		w.assigned[row.GatewayID] = true
		if row.State == "serving" {
			w.serving[row.UID] = append(w.serving[row.UID], row)
		}
	}
	if s.scaler != nil {
		for _, pair := range s.scaler.Replacements {
			w.replacing[asString(pair["sourceGatewayId"])] = true
		}
	}
	for _, root := range s.roots {
		w.shared[root.GatewayID] = sharedMember(&root)
	}
	var updates []string
	for _, root := range s.roots {
		if root.DesiredStatus == "paused" && root.GatewayClass == "isolated" {
			updates = append(updates, root.UpdatedBy)
		}
	}
	last, err := tx.Journal.GetOperations(ctx, updates)
	if err != nil {
		return err
	}
	s.decisions = map[string]releaseDecision{}
	for _, root := range s.roots {
		if root.DesiredStatus == "retired" {
			continue
		}
		id := root.GatewayID
		if rt := s.runtimes[id]; root.DesiredStatus == "paused" && rt != nil && rt.VM["status"] == "TERMINATED" {
			owner := s.users[ptrStringValue(root.OwnerUID)]
			ok, err := FrozenReturn(ctx, tx, &root, rt, &owner, s.now)
			if err != nil {
				return err
			}
			w.resumable[id] = ok
		}
		if op := last[root.UpdatedBy]; root.DesiredStatus == "paused" && !w.resumable[id] && op.RolledBack != nil && *op.RolledBack {
			rt := s.runtimes[id]
			owner := s.users[ptrStringValue(root.OwnerUID)]
			prior, err := RolledBackPrewarm(ctx, tx, &root, rt, &owner, s.now)
			if err != nil {
				return err
			}
			w.resumable[id] = prior != nil
		}
		d := s.assessment(root, w)
		if d.Action != "none" {
			owner := s.users[ptrStringValue(root.OwnerUID)]
			durable, err := HasDurableSelection(ctx, tx, owner.UID)
			if err != nil {
				return err
			}
			if durable {
				d = observe("deferred", "Builder has an accepted durable release selection")
			} else if d.Action == "prewarm" {
				ops, err := tx.Journal.ListOperationsByGateway(ctx, id, 1)
				if err != nil {
					return err
				}
				if len(ops) > 0 {
					d = s.prewarmBackoff(root, owner, ops[0], d)
				}
			}
		}
		s.decisions[id] = d
	}
	return nil
}

// A rolled-back update kept the computer running and its owner busy until the
// report deadline. Leave room for Shared moves before booting it again, unless
// the owner is waiting for it.
const rolledBackPrewarmRetryMs = int64(15 * time.Minute / time.Millisecond)

func (s *fleetSnapshot) prewarmBackoff(root platformstate.GatewayRoot, owner platformstate.PlatformUserRecord, op platformstate.OperationRecord, next releaseDecision) releaseDecision {
	gen, _ := parseJSONNumberInt64(op.Input["generation"])
	payload, _ := op.Input["payload"].(map[string]any)
	if op.Kind != "prewarm-gateway" || root.Allocation == nil || int64(root.Allocation.Generation) != gen || op.Input["uid"] != owner.UID || !SameGuestImages(payload, s.target.Payload) {
		return next
	}
	since := op.CreatedAt
	if op.CompletedAt != nil {
		since = *op.CompletedAt
	}
	age, retry := s.now-since, int64(30000)
	if op.RolledBack != nil && *op.RolledBack && owner.ActivationLease["status"] != "requested" {
		retry = rolledBackPrewarmRetryMs
	}
	if (op.Status == "failed" || op.Status == "rolled-back") && age < retry {
		return releaseDecision{"failed", "none", "Previous guest installation failed", since}
	}
	if op.Output["prewarmState"] != "ineligible" || age >= 60000 || root.UpdatedAt > since || owner.UpdatedAt > since {
		return next
	}
	if reason := asString(op.Output["ineligibleReason"]); reason != "" && op.Input["environmentRollout"] == true {
		return releaseDecision{"blocked", "none", reason, since}
	}
	return releaseDecision{"blocked", "none", "Previous prewarm was ineligible", since}
}

func (s *fleetSnapshot) canPlanSharedChartReplacement(root platformstate.GatewayRoot, payload map[string]any) bool {
	// Full snapshots include active rollout operations and runtime observations.
	if !s.want("gateways") || root.LatestRelease != root.DesiredRelease || !s.sharedServingRelease(root, payload) {
		return false
	}
	for _, op := range s.operations {
		if op.Kind == "rollout" && (ptrStringValue(op.GatewayID) == root.GatewayID || op.Input["gatewayId"] == root.GatewayID) {
			return false
		}
	}
	return true
}

func (s *fleetSnapshot) sharedServingRelease(root platformstate.GatewayRoot, payload map[string]any) bool {
	rt := s.runtimes[root.GatewayID]
	tag := asString(payload["imageTag"])
	ref, _, _ := strings.Cut(tag, "@")
	return ReadyForPlacement(&root, rt, s.now) && (rt.Heartbeat["version"] == tag || rt.Heartbeat["version"] == ref) && rt.Helm["imageTag"] == tag
}

func (s *fleetSnapshot) drainingServingRelease(root platformstate.GatewayRoot, payload map[string]any) bool {
	if root.DesiredStatus != "draining" || !sharedMember(&root) || root.LatestRelease != root.DesiredRelease {
		return false
	}
	root.DesiredStatus = "running"
	return s.sharedServingRelease(root, payload)
}

func (s *fleetSnapshot) assessment(root platformstate.GatewayRoot, w releaseWork) releaseDecision {
	id := root.GatewayID
	if root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return blocked("Gateway retirement or restart is unresolved")
	}
	rt := s.runtimes[id]
	active, busy := w.byGateway[id]
	latest := s.verified(root, root.LatestRelease)
	var live *platformstate.GatewayRelease
	if root.LiveRelease != nil {
		live = s.verified(root, *root.LiveRelease)
	}
	if root.GatewayClass == "shared" {
		if busy && active.Kind == "rollout" {
			return activeDecision(active, s.target)
		}
		if root.DesiredStatus != "running" {
			if live != nil && live.PayloadHash == s.target.PayloadHash && !w.replacing[id] && s.drainingServingRelease(root, live.Payload) {
				return observe("current", "Draining Shared gateway serves the target release")
			}
			return observe("deferred", "Shared gateway is not running")
		}
		if !sharedMember(&root) || live == nil || latest == nil {
			return blocked("Shared release identity is unavailable")
		}
		if live.Release != root.DesiredRelease || live.Release != root.LatestRelease {
			return releaseDecision{"upgrading", "none", "Shared desired release is not yet live", root.UpdatedAt}
		}
		if live.PayloadHash != s.target.PayloadHash {
			return observe("pending", "Shared pool replacement required")
		}
		if !s.sharedServingRelease(root, live.Payload) {
			return blocked("Shared runtime is not serving its live release")
		}
		return observe("current", "Shared release and installed software verified")
	}
	if rt != nil && rt.VMHome["durableRebuildCandidate"] != nil {
		candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
		if candidate["phase"] == "preparing" {
			return observe("deferred", "Preparing a durable rebuild candidate")
		}
		if candidate["phase"] != "promoted" {
			return blocked("Malformed rebuild home custody")
		}
	}
	owner, ok := s.users[ptrStringValue(root.OwnerUID)]
	if root.GatewayClass != "isolated" || !ok || !AccountAllowsInteractiveAccess(&owner) {
		return blocked("Interactive owner is unavailable")
	}
	if owner.Home.HomeArchive != nil && owner.Home.HomeArchive["phase"] != "restored" {
		return observe("deferred", "Home is under snapshot custody")
	}
	fences := owner.Fences
	if fences.Migration != nil || fences.ComputerRecovery != nil || fences.RestoreFence != nil || fences.RuntimeResetPending() {
		return blocked("Owner transfer or recovery is unresolved")
	}
	if !busy {
		active, busy = w.byOwner[owner.UID]
	}
	if busy {
		return activeDecision(active, s.target)
	}
	if sleep := s.sleepStates[id]; sleep != nil && sleep.SleepState == platformstate.SleepStateSleeping {
		if live != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease &&
			SameGuestImages(live.Payload, s.target.Payload) &&
			(sleep.SnapshotRelease == nil || *sleep.SnapshotRelease == int64(*root.LiveRelease)) &&
			sleep.WakeMode != platformstate.WakeModeColdUpgrade {
			return observe("sleeping-current", "Sleeping gateway matches target release")
		}
		return observe("sleeping-behind", "Sleeping gateway will cold-upgrade on next wake")
	}
	if latest == nil || rt == nil {
		return blocked("Live release or runtime is unverified")
	}
	if root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return releaseDecision{"upgrading", "none", "Waiting for the desired release", root.UpdatedAt}
	}
	if live == nil || rt.Release != live.Release || !SameGuestImages(s.target.Payload, s.target.Payload) {
		return blocked("Release identity is unavailable")
	}
	if ptrStringValue(rt.Runtime) != "gce-vm" || root.DesiredStatus != "running" && root.DesiredStatus != "paused" {
		return observe("deferred", "Waiting for a stable guest")
	}
	if root.DesiredStatus == "paused" && rt.VM["status"] != "SUSPENDED" && !w.resumable[id] {
		return blocked("Retained VM is not suspended")
	}
	observed, _ := parseJSONNumberInt64(rt.VMImages["observedAt"])
	started, _ := parseJSONNumberInt64(rt.VM["startedAt"])
	if observed > 0 && rt.VMImages["instanceId"] == rt.VM["instanceId"] && (observed > s.now || observed < started && !w.resumable[id]) {
		return blocked("Guest image receipt is outside the current boot")
	}
	installed := GuestInstalled(root, rt, live.Payload, s.now)
	if installed && SameGuestImages(live.Payload, s.target.Payload) && !(w.resumable[id] && vmhealth.BootRecoveryBlocked(rt)) {
		return observe("current", "Installed guest and live release verified")
	}
	if !ParkedCandidate(&root, &owner, owner.UID) || owner.Slug == nil || ptrStringValue(root.BuilderSlug) != *owner.Slug {
		return blocked("Isolated allocation ownership is unverified")
	}
	rows := w.serving[owner.UID]
	if owner.Gateway == nil || len(rows) != 1 || owner.Gateway.GatewayID != rows[0].GatewayID || rows[0].Slug != *owner.Slug {
		return blocked("Gateway has no unique serving owner")
	}
	lease := owner.ActivationLease
	if root.DesiredStatus == "paused" {
		source := owner.Gateway.GatewayID
		if w.assigned[id] || !w.shared[source] {
			return blocked("Shared owner assignment is unverified")
		}
		if w.replacing[source] {
			return observe("deferred", "Owner's Shared gateway is being replaced")
		}
		if status := asString(lease["status"]); status != "" && status != "parked" && status != "failed" {
			gen, _ := parseJSONNumberInt64(lease["generation"])
			if !(status == "requested" && lease["targetGatewayId"] == nil && gen > int64(root.Allocation.Generation)) {
				return observe("deferred", "Customer demand has priority")
			}
		}
		if asString(owner.Home.HomeDisk["id"]) == "" || asString(rt.VM["instanceId"]) == "" {
			return blocked("Retained VM or home disk identity is unavailable")
		}
		if strings.HasPrefix(root.Allocation.LeaseID, "operator-") {
			return observe("deferred", "Operator allocation requires a paired move")
		}
		return releaseDecision{"pending", "prewarm", "Empty retained guest needs an in-place installation", 0}
	}
	if rows[0].GatewayID != id {
		return blocked("The isolated gateway has no unique serving owner")
	}
	if !leaseOwned(&owner, &root, &rows[0], root.Allocation.LeaseID, root.Allocation.Generation) || lease["returnOperationId"] != nil || lease["returnRequestedAt"] != nil {
		return observe("deferred", "Waiting for the active owner lease")
	}
	if !installed {
		return blocked("The running guest has no verified live installation")
	}
	return releaseDecision{"pending", "reconcile-live", "Serving guest requires a rollout or durable rebuild", 0}
}
