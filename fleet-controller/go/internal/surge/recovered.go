package surge

import (
	"context"
	"reflect"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type RecoveryEvidence struct {
	Root              platformstate.GatewayRoot
	Release           platformstate.GatewayRelease
	Recovery, Rollout platformstate.OperationRecord
	ActiveRollouts    []platformstate.OperationRecord
	Source, Target    SurgePod
	HealthyBuild      string
	Assignments       []platformstate.GatewayAssignment
	Owners            map[string]platformstate.PlatformUserRecord
}

var imageDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
var timeoutSuffix = regexp.MustCompile("^[1-9][0-9]*ms(?: — .+)?$")

func ImmutableImage(ref string) string {
	ref = strings.TrimPrefix(ref, "docker-pullable://")
	name, digest, ok := strings.Cut(ref, "@")
	if !ok || !imageDigest.MatchString(digest) || name == "" {
		return ""
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	if name == "" {
		return ""
	}
	return name + "@" + digest
}
func podRunsImage(p SurgePod, want string) bool {
	return p.UID != "" && p.GatewayContainerRunning && !p.Terminating && !p.CrashLooping && want != "" && ImmutableImage(p.Image) == want && ImmutableImage(p.ObservedGatewayImage) == want
}
func object(v any) map[string]any { m, _ := v.(map[string]any); return m }
func stringOf(v any) string       { s, _ := v.(string); return s }
func (e RecoveryEvidence) ownsForwardSurge() bool {
	id := e.Root.GatewayID
	target := e.Target.UID
	op := "surge-" + id + "-" + target
	for _, a := range e.Assignments {
		c := a.SharedSurgeForwardRecovery
		if a.GatewayID != id || a.UID == "" || a.Slug == "" || a.State != "quiescing" || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != op || c["operationId"] != op || c["targetPodUid"] != target || c["receivingPodUid"] != target {
			continue
		}
		u, ok := e.Owners[a.UID]
		if ok && u.UID == a.UID && u.Slug != nil && *u.Slug == a.Slug && u.Gateway != nil && u.Gateway.GatewayID == id && u.Fences.RestoreFence == nil && u.Fences.SourceTransferFence == nil && u.Fences.Migration["state"] == "moving" && u.Fences.Migration["operationId"] == op {
			return true
		}
	}
	return false
}
func (e RecoveryEvidence) timedOut(tag string) bool {
	op := e.Rollout
	if op.Status != "failed" || op.CompletedAt == nil || op.RolledBack != nil && *op.RolledBack || op.Error == nil {
		return false
	}
	suffix, ok := strings.CutPrefix(*op.Error, "roll of "+e.Root.GatewayID+" to "+tag+" did not converge within ")
	if !ok || !timeoutSuffix.MatchString(suffix) {
		return false
	}
	for _, step := range op.Steps {
		m := object(step)
		if m["name"] == "release-roll" && m["status"] == "failed" && m["error"] == *op.Error {
			return true
		}
	}
	return false
}
func (e RecoveryEvidence) Matches() bool {
	root, rel, repair, roll := e.Root, e.Release, e.Recovery, e.Rollout
	id := root.GatewayID
	if id == "" || root.GatewayClass != "shared" || root.DesiredStatus != "draining" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil || root.LiveRelease == nil || *root.LiveRelease == root.DesiredRelease || root.LatestRelease != root.DesiredRelease {
		return false
	}
	p := rel.Payload
	if rel.GatewayID != id || rel.Release != root.DesiredRelease || rel.CreatedBy != repair.ID || helm.CanonicalFingerprint(p) != rel.PayloadHash || e.HealthyBuild == "" || p["openclawSourceSha"] != e.HealthyBuild {
		return false
	}
	repo, tag := stringOf(p["imageRepository"]), stringOf(p["imageTag"])
	image := ImmutableImage(repo + ":" + tag)
	if !e.Source.Ready || e.Source.UID == e.Target.UID || !podRunsImage(e.Source, image) || !podRunsImage(e.Target, image) {
		return false
	}
	requested, _ := asInt(roll.Input["targetRelease"])
	if roll.Kind != "rollout" || roll.ID == "" || roll.Origin == nil || *roll.Origin != "operator" || roll.CreatedBy == nil || *roll.CreatedBy != repair.ID || roll.Input["gatewayId"] != id || requested != root.DesiredRelease || roll.Input["imageRepository"] != repo || roll.Input["imageTag"] != tag {
		return false
	}
	receipt := repair.SourceRuntimeRecovery
	release, health, installed := object(receipt["release"]), object(receipt["managementHealth"]), object(receipt["installedImage"])
	recorded, _ := asInt(release["release"])
	if repair.Kind != "restart-gateway" || repair.ID == "" || repair.Status != "succeeded" || repair.Input["gatewayId"] != id || !reflect.DeepEqual(object(repair.Input["sourceRecovery"])["payload"], p) || receipt["gatewayId"] != id || release["operationId"] != roll.ID || recorded != requested || health["health"] != true || health["attemptId"] != repair.ID || receipt["podUid"] != e.Source.UID || installed["podUid"] != e.Source.UID || ImmutableImage(stringOf(installed["gatewayImageId"])) != image {
		return false
	}
	active := 0
	for _, op := range e.ActiveRollouts {
		if op.Input["gatewayId"] != id {
			continue
		}
		if op.ID != roll.ID || op.Status != "running" {
			return false
		}
		active++
	}
	if roll.Status == "running" {
		return active == 1
	}
	return active == 0 && e.timedOut(tag) && e.ownsForwardSurge()
}

func VerifyRecoveredSurge(ctx context.Context, store *platformstate.Store, root platformstate.GatewayRoot, source, target SurgePod, build string) (bool, error) {
	valid := false
	err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "surge.recovered-shared-forward-authority", ReadOnly: true}, func(tx *platformstate.Store) error {
		valid = false
		current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
		if err != nil || current == nil || current.Revision != root.Revision {
			return err
		}
		rel, err := tx.Gateways.GetRelease(ctx, root.GatewayID, current.DesiredRelease)
		if err != nil || rel == nil || rel.CreatedBy == "" {
			return err
		}
		repair, err := tx.Journal.GetOperation(ctx, rel.CreatedBy)
		if err != nil || repair == nil {
			return err
		}
		opID := stringOf(object(repair.SourceRuntimeRecovery["release"])["operationId"])
		if opID == "" {
			return nil
		}
		roll, err := tx.Journal.GetOperation(ctx, opID)
		if err != nil || roll == nil {
			return err
		}
		active, err := tx.Journal.ListOperationsByKind(ctx, "rollout", "running", "pending")
		if err != nil {
			return err
		}
		e := RecoveryEvidence{Root: *current, Release: *rel, Recovery: *repair, Rollout: *roll, ActiveRollouts: active, Source: source, Target: target, HealthyBuild: build, Owners: map[string]platformstate.PlatformUserRecord{}}
		if roll.Status == "failed" {
			rows, err := tx.Gateways.ListAssignments(ctx, root.GatewayID, 0)
			if err != nil {
				return err
			}
			e.Assignments = rows
			for _, a := range rows {
				if a.State != "quiescing" || a.SharedSurgeForwardRecovery == nil {
					continue
				}
				user, err := tx.Users.Get(ctx, a.UID)
				if err != nil {
					return err
				}
				if user != nil {
					e.Owners[a.UID] = *user
				}
			}
		}
		valid = e.Matches()
		return nil
	})
	return valid, err
}
