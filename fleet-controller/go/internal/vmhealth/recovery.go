package vmhealth

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"

	"maps"
	"regexp"
	"strings"
)

var bootPointID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[a-f0-9]{32}$`)

// BootRecoveryBlocked distinguishes the broker's ordinary vm-runtime sample
// from an unknown or unsafe recovery state. Suspension can retain a sample
// indefinitely. It must still belong to this instance and boot, and it never
// substitutes for fresh proof when authorizing a repair or a replacement.
func BootRecoveryBlocked(r *platformstate.FleetRegistryRecord) bool {
	return recoveryBlocked(r, 0)
}

func baseBootRecoveryBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r == nil {
		return true
	}
	sample := r.VMBootRecovery
	if sample == nil {
		return false
	}
	instance, _ := r.VM["instanceId"].(string)
	version, _ := sample["bundleVersion"].(string)
	if r.Runtime == nil || *r.Runtime != "gce-vm" || instance == "" || len(sample) != 7 || sample["instanceId"] != instance ||
		strings.TrimSpace(version) == "" {
		return true
	}
	observed := integer(sample, "observedAt")
	if observed <= 0 || integer(sample, "freeBytes") < 2<<30 {
		return true
	}
	if r.VM["startedAt"] != nil {
		start := integer(r.VM, "startedAt")
		if start < 0 || observed < start {
			return true
		}
	}
	point, exists := sample["currentPointId"]
	if !exists {
		return true
	}
	switch integer(sample, "retainedPoints") {
	case 0:
		return point != nil
	case 1:
		id, _ := point.(string)
		return !bootPointID.MatchString(id)
	default:
		return true
	}
}

// EarlierBootSampleBlocked is BootRecoveryBlocked for a guest that is off and
// never reported after its last start: only the age of the sample is excused.
// The sample can also be the frozen one of its last acknowledged checkpoint.
func EarlierBootSampleBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r == nil || integer(r.VM, "startedAt") < 0 {
		return true
	}
	earlier := *r
	earlier.VM = maps.Clone(r.VM)
	delete(earlier.VM, "startedAt")
	if !BootRecoveryBlocked(&earlier) {
		return false
	}
	at := acknowledgedCheckpoint(r)
	if at == 0 || integer(r.VMBootRecovery, "observedAt") >= integer(r.VM, "startedAt") {
		return true
	}
	earlier.VM["startedAt"] = at
	return recoveryBlocked(&earlier, at)
}

// acknowledgedCheckpoint returns when the last checkpoint of this instance was
// requested, or 0 if that checkpoint did not complete.
func acknowledgedCheckpoint(r *platformstate.FleetRegistryRecord) int64 {
	at := integer(r.VMHome, "checkpointAcknowledgedAt")
	last, _ := r.VMHome["lastCheckpoint"].(map[string]any)
	if at <= 0 || last["instanceId"] != r.VM["instanceId"] || integer(last, "completedAt") < at {
		return 0
	}
	return at
}

func recoveryBlocked(r *platformstate.FleetRegistryRecord, heldAt int64) bool {
	if baseBootRecoveryBlocked(r) {
		return true
	}
	sample := r.VMBootRecovery
	if sample == nil || sample["ready"] == true {
		return false
	}
	version, _ := sample["bundleVersion"].(string)
	observed := integer(sample, "observedAt")
	// A requested checkpoint freezes both writers, including the
	// gateway that would otherwise answer the boot readiness probe.
	return sample["ready"] != false || heldAt <= 0 || observed < heldAt || version != "unavailable" ||
		integer(r.VM, "startedAt") <= 0 || integer(r.VM, "startedAt") > heldAt || integer(sample, "retainedPoints") != 1
}

// StoppedBeforeService checks only the stopped guest's observations. The
// retirement controller must independently verify custody and recovery.
func StoppedBeforeService(r *platformstate.FleetRegistryRecord) bool {
	if r == nil || r.VM["status"] != "TERMINATED" || r.VM["stopReason"] != "operator" ||
		r.VMInstance["replicas"] == nil || integer(r.VMInstance, "replicas") != 0 ||
		r.VMBootRecovery == nil || unavailableCandidateSampleBlocked(r) ||
		integer(r.VMBootRecovery, "retainedPoints") != 1 {
		return false
	}
	start, beat := integer(r.VM, "startedAt"), integer(r.Heartbeat, "lastHeartbeatAt")
	return beat > 0 && beat < start && integer(r.VMBootRecovery, "observedAt") <= integer(r.VM, "updatedAt")
}

func unavailableCandidateSampleBlocked(r *platformstate.FleetRegistryRecord) bool {
	if baseBootRecoveryBlocked(r) {
		return true
	}
	sample := r.VMBootRecovery
	if sample == nil {
		return false
	}
	version, _ := sample["bundleVersion"].(string)
	return sample["ready"] != false || version != "unavailable" || integer(r.VM, "startedAt") <= 0
}

func candidateBase(r *platformstate.FleetRegistryRecord, lifecycle, phase string) (map[string]any, string, bool) {
	if r == nil || r.Lifecycle != lifecycle || r.VMStopOnPark != nil ||
		r.VMHome["durableRebuildRetiredHome"] != nil || r.VMHome["returnOperationId"] != nil ||
		r.VMHome["checkpointRequestedAt"] != nil || r.VMHome["parkRequestedAt"] != nil {
		return nil, "", false
	}
	cand, _ := r.VMHome["durableRebuildCandidate"].(map[string]any)
	uid, _ := cand["uid"].(string)
	if cand == nil || cand["phase"] != phase || uid == "" ||
		r.VMInstance == nil || r.VMInstance["ownerUid"] != uid ||
		cand["instanceId"] == nil || cand["instanceId"] != r.VM["instanceId"] {
		return nil, "", false
	}
	return cand, uid, true
}

// HeldCandidateBootRecoveryBlocked permits an unavailable boot probe only for
// an unpromoted durableRebuildCandidate while its prelaunch hold keeps the
// local readiness probe at HTTP 503.
func HeldCandidateBootRecoveryBlocked(r *platformstate.FleetRegistryRecord) bool {
	if !BootRecoveryBlocked(r) {
		return false
	}
	if _, _, ok := candidateBase(r, "provisioning", "preparing"); !ok {
		return true
	}
	return unavailableCandidateSampleBlocked(r)
}

// PromotedCandidateBootRecoveryBlocked permits the candidate's prelaunch
// unavailable probe only while the committed durable rebuild that promoted it
// is still activating the target before completion.
func PromotedCandidateBootRecoveryBlocked(r *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if !BootRecoveryBlocked(r) {
		return false
	}
	cand, uid, ok := candidateBase(r, "serving", "promoted")
	if !ok || op == nil || op.ID == "" || op.Kind != "migrate-user" || op.Status != "running" ||
		op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 ||
		op.CancellationRequestedAt != nil || op.SupersededBy != nil ||
		op.Input["durableRebuild"] != true || op.Input["source"] != "operator-durable-rebuild" ||
		op.Input["toGatewayId"] != r.GatewayID || op.Output["rebuildVersion"] != "1" ||
		op.RestoreAttempt["phase"] != "acknowledged" ||
		uid != op.Input["uid"] || cand["sourceGatewayId"] != op.Input["fromGatewayId"] ||
		op.Input["targetInstanceId"] != r.VM["instanceId"] {
		return true
	}
	phase, _ := op.Output["phase"].(string)
	if phase != "acknowledged" && phase != "activated" && phase != "serving" {
		return true
	}
	return unavailableCandidateSampleBlocked(r)
}

func integer(record map[string]any, key string) int64 {
	const maxSafe = 1<<53 - 1
	var n int64
	switch v := record[key].(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if !(v >= 0 && v <= maxSafe) || float64(int64(v)) != v {
			return -1
		}
		n = int64(v)
	default:
		return -1
	}
	if n < 0 || n > maxSafe {
		return -1
	}
	return n
}

// ParkCheckpointBlocked permits an unavailable probe only for a current
// checkpoint hold. This does not attest completion or authorize power changes.
func ParkCheckpointBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r == nil {
		return true
	}
	requested := integer(r.VMHome, "parkRequestedAt")
	if requested <= 0 || integer(r.VMHome, "checkpointRequestedAt") != requested {
		return BootRecoveryBlocked(r)
	}
	return recoveryBlocked(r, requested)
}

// SuspendedCheckpointBlocked is only used to wake an idle, suspended guest.
// Its writers remain frozen until the guest next polls the cleared request.
func SuspendedCheckpointBlocked(r *platformstate.FleetRegistryRecord) bool {
	if !BootRecoveryBlocked(r) {
		return false
	}
	return r == nil || r.VM["status"] != "SUSPENDED" || idleCheckpointBlocked(r)
}
func idleCheckpointBlocked(r *platformstate.FleetRegistryRecord) bool {
	if r.VM["stopReason"] != "idle" || integer(r.VMInstance, "replicas") != 0 ||
		r.VMHome["checkpointRequestedAt"] != nil || r.VMHome["parkRequestedAt"] != nil || r.VMHome["returnOperationId"] != nil {
		return true
	}
	at := acknowledgedCheckpoint(r)
	return at == 0 || recoveryBlocked(r, at)
}

// ReturnCheckpointBlocked applies only after a native return cutover.
// The committing transaction stamps the exact guest and request. After
// release the agent can still report the last held sample during thaw.
// The scheduler and power stages always require the independent ACK.
func ReturnCheckpointBlocked(r *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if !BootRecoveryBlocked(r) {
		return false
	}
	if r == nil || op == nil || op.Kind != "migrate-user" || op.ID == "" || (op.Status != "running" && op.Status != "succeeded") ||
		op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 || op.Input["fromGatewayId"] != r.GatewayID ||
		op.Output["returnInstance"] != r.VM["instanceId"] || op.Input["uid"] != r.VMInstance["ownerUid"] || op.Input["userSlug"] != r.VMInstance["builderSlug"] ||
		op.CancellationRequestedAt != nil {
		return true
	}
	// The caller still verifies the lease generation, assigned owner
	// and authorized route against the current user and gateway roots.
	manual := op.Origin != nil && *op.Origin == "operator" && op.Input["source"] == nil
	if !manual && op.Input["source"] != "builder-activation-lease" {
		return true
	}
	at := *op.CutoverCommittedAt
	home := r.VMHome
	if ReturnCheckpointMissed(r, op) {
		return op.Output["nativeSourcePark"] != nil && op.Status != "running"
	}
	if home["returnOperationId"] != nil || home["parkRequestedAt"] != nil || home["checkpointRequestedAt"] != nil {
		return op.Status != "running" || r.VM["status"] != "RUNNING" || integer(r.VMInstance, "replicas") != 1 ||
			home["returnOperationId"] != op.ID || integer(home, "parkRequestedAt") != at || integer(home, "checkpointRequestedAt") != at || recoveryBlocked(r, at)
	}
	if integer(home, "checkpointAcknowledgedAt") != at {
		return true
	}
	if r.VM["status"] == "TERMINATED" {
		park, _ := op.Output["nativeSourcePark"].(map[string]any)
		return park["parked"] != "stopped" || idleCheckpointBlocked(r)
	}
	if r.VM["status"] == "SUSPENDED" {
		return SuspendedCheckpointBlocked(r)
	}
	last, _ := home["lastCheckpoint"].(map[string]any)
	return op.Status != "running" || r.VM["status"] != "RUNNING" || integer(r.VMInstance, "replicas") != 1 ||
		last["instanceId"] != r.VM["instanceId"] || integer(last, "completedAt") < at || recoveryBlocked(r, at)
}

const StartRefused = "start-refused"

// ReturnCheckpointMissed recognizes a committed return whose stopped guest
// recovery refuses to restart before it acknowledges the commit's checkpoint,
// both before and after its stopped park.
func ReturnCheckpointMissed(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if rt == nil || op == nil || op.Kind != "migrate-user" || op.ID == "" || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 ||
		rt.VM["instanceId"] == nil || op.Output["returnInstance"] != rt.VM["instanceId"] || op.Input["fromGatewayId"] != rt.GatewayID || rt.VM["status"] != "TERMINATED" {
		return false
	}
	at := *op.CutoverCommittedAt
	home := rt.VMHome
	if integer(home, "checkpointAcknowledgedAt") == at {
		return false
	}
	park, _ := op.Output["nativeSourcePark"].(map[string]any)
	if park == nil {
		return home["returnOperationId"] == op.ID && integer(home, "checkpointRequestedAt") == at && integer(home, "parkRequestedAt") == at && (rt.VM["stopReason"] == StartRefused || ParkCheckpointBlocked(rt))
	}
	return park["parked"] == "stopped" && home["returnOperationId"] == nil && home["checkpointRequestedAt"] == nil && home["parkRequestedAt"] == nil
}

// ReleasedReturnCheckpoint binds the final ACK to the committed guest even
// if the latest health sample is ready and no longer reflects the writer hold.
func ReleasedReturnCheckpoint(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	if rt == nil || op == nil || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 {
		return false
	}
	if ReturnCheckpointMissed(rt, op) {
		return true
	}
	at := *op.CutoverCommittedAt
	home := rt.VMHome
	last, _ := home["lastCheckpoint"].(map[string]any)
	return op.Output["returnInstance"] == rt.VM["instanceId"] && rt.VM["instanceId"] != nil &&
		home["checkpointRequestedAt"] == nil && home["parkRequestedAt"] == nil && home["returnOperationId"] == nil &&
		integer(home, "checkpointAcknowledgedAt") == at && last["instanceId"] == rt.VM["instanceId"] && integer(last, "completedAt") >= at
}

// FrozenReturnParkObserved recognizes only an incomplete registry observation.
// The move must still prove its active park step, provider state and disk custody.
// Keep this separate from all admission, wake and completed park checks.
func FrozenReturnParkObserved(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord) bool {
	return ReleasedReturnCheckpoint(rt, op) && op.Kind == "migrate-user" && op.Status == "running" &&
		op.ID != "" && op.CancellationRequestedAt == nil && op.SupersededBy == nil && op.Output["nativeSourcePark"] == nil &&
		op.Input["fromGatewayId"] == rt.GatewayID && op.Input["uid"] == rt.VMInstance["ownerUid"] && op.Input["userSlug"] == rt.VMInstance["builderSlug"] &&
		integer(rt.VMInstance, "replicas") == 1 && rt.VM["stopReason"] == nil && rt.VMStopOnPark == nil &&
		rt.VMBootRecovery["ready"] == false && !recoveryBlocked(rt, *op.CutoverCommittedAt)
}

// ReturnParkMatches requires both durable custody records for a stopped
// computer. A generic preemption or a stale suspension cannot satisfy it.
func ReturnParkMatches(rt *platformstate.FleetRegistryRecord, op *platformstate.OperationRecord, owner *platformstate.PlatformUserRecord) bool {
	if rt == nil || op == nil || owner == nil {
		return false
	}
	park, _ := op.Output["nativeSourcePark"].(map[string]any)
	if rt.VM["status"] == "SUSPENDED" {
		return park["parked"] == "suspended"
	}
	disk := owner.Home.HomeDisk
	return rt.VM["status"] == "TERMINATED" && rt.VM["stopReason"] == "idle" && integer(rt.VMInstance, "replicas") == 0 &&
		ReleasedReturnCheckpoint(rt, op) && park["parked"] == "stopped" &&
		park["instanceName"] == rt.VM["instanceName"] && park["zone"] == rt.VM["zone"] && disk["id"] != nil && disk["source"] != nil &&
		park["homeDiskId"] == disk["id"] && park["homeDiskSource"] == disk["source"]
}
