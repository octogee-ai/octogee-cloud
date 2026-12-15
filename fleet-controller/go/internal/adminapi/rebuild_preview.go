package adminapi

import (
	"context"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var validPreviewPath = regexp.MustCompile("^[^\\x00-\\x1f]{1,512}$")

type rebuildSelection struct {
	wake               *wakeRequest
	uid, actor, target string
	owner, environment bool
	build              *ResolvedGatewayRelease
}
type rebuildPreview struct {
	scope   map[string]any
	plan    *RebuildPlan
	ip      string
	skipped []map[string]any
}

func (p rebuildPreview) approval() map[string]any {
	if p.plan == nil || p.skipped == nil {
		return nil
	}
	return map[string]any{"configRevision": p.plan.Revision, "workspaceCheckpoint": rebuildDigest(p.plan.Commits), "scheduleCheckpoint": p.plan.ScheduleHash, "configOmissions": p.skipped, "heldScheduleIds": p.plan.HeldIDs()}
}
func (p rebuildPreview) id() string {
	if p.approval() == nil {
		return ""
	}
	return "rebuild-" + rebuildDigest([]any{p.scope, p.approval(), p.plan.Held})
}
func (p rebuildPreview) response(version string) map[string]any {
	target := maps.Clone(rebuildMap(p.scope["targetRelease"]))
	target["sourceSha"], target["openclawVersion"] = p.scope["sourceSha"], version
	out := map[string]any{"target": target, "fromGatewayId": p.scope["fromGatewayId"], "sourceAssignmentEpoch": p.scope["expectedSourceEpoch"]}
	if hash := p.scope["sourcePayloadHash"]; hash != nil {
		out["sourcePayloadHash"] = hash
	}
	if p.id() == "" {
		out["status"], out["reason"] = "blocked", "The exact-target compatibility and durable context preflight is unavailable"
	} else {
		out["status"], out["previewId"], out["skippedSettings"], out["heldSchedules"] = "ready", p.id(), p.skipped, p.plan.Held
		out["interruption"] = "Required while source turns are settled and the destination is restored"
	}
	return out
}
func ReadRebuildPlan(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, source string, epoch int, revision string) (*RebuildPlan, error) {
	if u == nil || u.Slug == nil || !configRevisionPattern.MatchString(revision) {
		return nil, nil
	}
	return ReadDisklessPlan(ctx, tx, u, source, epoch, revision)
}

// ReadDisklessPlan validates the saved work and reauthorizes declarations.
// Same-build diskless restores do not require a fresh config revision.
func ReadDisklessPlan(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord, source string, epoch int, revision string) (*RebuildPlan, error) {
	if u == nil || u.Slug == nil {
		return nil, nil
	}
	w, s := u.WorkspaceCheckpoint, u.ScheduleCheckpoint
	for _, cp := range []map[string]any{w, s} {
		n, ok := parseJSONNumberInt64(cp["assignmentEpoch"])
		if !ok || n != int64(epoch) || cp["gatewayId"] != source {
			return nil, nil
		}
	}
	p := &RebuildPlan{Commits: rebuildMap(w["commits"]), Revision: revision, Snapshot: rebuildMap(s["snapshot"])}
	if !validWorkspace(p.Commits) {
		return nil, nil
	}
	channels, err := tx.Workspaces.ListChannels(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: *u.Slug})
	if err != nil {
		return nil, err
	}
	channel := ""
	for _, c := range channels {
		if ptrStringValue(c.Kind) == "coach-dm" && ptrStringValue(c.MattermostChannelID) != "" {
			if channel != "" {
				channel = ""
				break
			}
			channel = *c.MattermostChannelID
		}
	}
	if !p.parseSchedule(*u.Slug, channel, ptrStringValue(u.MattermostUserID)) {
		return nil, nil
	}
	return p, nil
}
func (q rebuildSelection) read(ctx context.Context, tx *platformstate.Store, now int64) (rebuildPreview, error) {
	var p rebuildPreview
	if q.environment {
		pinned, err := HasDurableSelection(ctx, tx, q.uid)
		if err != nil {
			return p, err
		}
		if pinned {
			return p, rebuildConflict("Builder has an accepted durable release selection")
		}
	}
	o, err := readRebuildOwner(ctx, tx, q.uid, q.owner || q.environment, now)
	if err != nil {
		return p, err
	}
	if err := q.wake.validate(ctx, tx, o.user); err != nil {
		return p, err
	}
	scope, err := o.sourceIdentity(ctx, tx, now)
	if err != nil {
		return p, err
	}
	root, err := tx.Gateways.GetRoot(ctx, q.target)
	if err != nil {
		return p, err
	}
	rt, err := tx.FleetRegistry.Get(ctx, q.target)
	if err != nil {
		return p, err
	}
	if root == nil || ptrStringValue(root.OwnerUID) != q.uid || root.LiveRelease == nil || *root.LiveRelease != 1 || !HeldRebuildGuest(*root, rt, q.build.Artifact, now) {
		return p, rebuildConflict("A verified held destination is required")
	}
	if _, err = RebuildCandidateOwner(ctx, tx, *root, rt, now); err != nil {
		return p, err
	}
	marker := rebuildMap(rt.VMHome["durableRebuildCandidate"])
	release := rebuildMap(marker["targetRelease"])
	if release["payloadHash"] != q.build.PayloadHash || release["openclawSourceSha"] != q.build.OpenClawSourceSHA {
		return p, rebuildConflict("The destination build differs from the published selection")
	}
	a := o.assignment
	scope["uid"], scope["userSlug"], scope["fromGatewayId"], scope["expectedSourceEpoch"] = q.uid, a.Slug, a.GatewayID, a.Epoch
	scope["toGatewayId"], scope["targetInstanceId"], scope["targetRelease"] = q.target, marker["instanceId"], release
	scope["sourceSha"], scope["manifestDigest"] = q.build.SourceSHA, q.build.ManifestDigest
	if q.owner {
		scope["ownerRequested"] = true
	}
	if q.environment {
		scope["environmentBuilderRollout"] = true
	}
	if o.release != nil {
		scope["sourcePayloadHash"] = o.release.PayloadHash
	}
	p.scope, p.ip = scope, asString(rt.VM["internalIp"])
	heartbeat := o.runtime.Heartbeat
	at, ok := parseJSONNumberInt64(heartbeat["lastHeartbeatAt"])
	if !ok || at > now || now-at > 180000 {
		return p, nil
	}
	revision := asString(scope["sourceConfigRevision"])
	if revision == "" {
		config := rebuildMap(heartbeat["configStatus"])
		if config["state"] != "clean" {
			return p, nil
		}
		revision = asString(config["acceptedCommit"])
	}
	p.plan, err = ReadRebuildPlan(ctx, tx, o.user, a.GatewayID, a.Epoch, revision)
	return p, err
}
func (q rebuildSelection) preflight(ctx context.Context, deps *ServerDeps) (rebuildPreview, error) {
	var p rebuildPreview
	err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "operator.rebuild.preview", ReadOnly: true}, func(tx *platformstate.Store) error {
		var err error
		p, err = q.read(ctx, tx, deps.Now().UnixMilli())
		return err
	})
	if err != nil || p.plan == nil || deps.RebuildPreflight == nil || net.ParseIP(p.ip) == nil {
		return p, err
	}
	candidate := fields(p.scope, "fromGatewayId", "targetInstanceId", "targetRelease")
	candidate["sourceAssignmentEpoch"] = p.scope["expectedSourceEpoch"]
	body := map[string]any{"migrationId": "mig-preflight-" + randomHexBytes(16), "gatewayId": q.target, "uid": q.uid, "slug": p.scope["userSlug"], "expectedSystemConfigCommit": p.plan.Revision, "targetOpenClawSourceSha": q.build.OpenClawSourceSHA, "isolatedCandidate": candidate}
	out, err := deps.RebuildPreflight(ctx, p.ip, q.target, body)
	if err != nil || out["configRevision"] != p.plan.Revision {
		return p, nil
	}
	p.skipped, _ = RebuildOmissions(out["skippedSettings"])
	return p, nil
}
func RebuildOmissions(v any) ([]map[string]any, bool) {
	rows, ok := v.([]any)
	if !ok || len(rows) > 1000 {
		return nil, false
	}
	skipped := make([]map[string]any, 0, len(rows))
	paths := map[string]bool{}
	for _, raw := range rows {
		item := rebuildMap(raw)
		path := asString(item["path"])
		if item["reason"] != "target_rejected" || !validPreviewPath.MatchString(path) || paths[path] {
			return nil, false
		}
		paths[path] = true
		skipped = append(skipped, fields(item, "path", "reason"))
	}
	slices.SortFunc(skipped, func(a, b map[string]any) int { return strings.Compare(asString(a["path"]), asString(b["path"])) })
	return skipped, true
}

func (q rebuildSelection) receipt(op *platformstate.OperationRecord) (map[string]any, error) {
	if !q.wake.matches(rebuildMap(op.Input["wakeLease"])) || op.Kind != "migrate-user" || ptrStringValue(op.InputUID) != q.uid || ptrStringValue(op.CreatedBy) != q.actor || op.Input["uid"] != q.uid || op.Input["source"] != rebuildSource || op.Input["durableRebuild"] != true || op.Input["toGatewayId"] != q.target || op.Input["sourceSha"] != q.build.SourceSHA || op.Input["manifestDigest"] != q.build.ManifestDigest || (op.Input["ownerRequested"] == true) != q.owner || (op.Input["environmentBuilderRollout"] == true) != q.environment {
		return nil, rebuildConflict("The confirmation does not match the recorded rebuild")
	}
	return map[string]any{"operationId": op.ID, "acceptedAt": op.CreatedAt, "sourceAssignmentEpoch": op.Input["expectedSourceEpoch"]}, nil
}
func (q rebuildSelection) confirm(ctx context.Context, deps *ServerDeps, id string, dry bool) (map[string]any, error) {
	existing, err := deps.Store.Journal.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return q.receipt(existing)
	}
	p, err := q.preflight(ctx, deps)
	if err != nil {
		return nil, err
	}
	if id == "" || p.id() != id {
		return nil, rebuildConflict("The rebuild preview has changed")
	}
	if (q.environment || q.wake != nil) && (len(p.skipped) > 0 || len(p.plan.Held) > 0) {
		return nil, rebuildConflict("The automatic rebuild requires operator review")
	}
	var out map[string]any
	err = deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "operator.rebuild.enqueue", ReadOnly: dry}, func(tx *platformstate.Store) error {
		prior, err := tx.Journal.GetOperation(ctx, id)
		if err != nil {
			return err
		}
		if prior != nil {
			out, err = q.receipt(prior)
			return err
		}
		now := deps.Now().UnixMilli()
		current, err := q.read(ctx, tx, now)
		if err != nil {
			return err
		}
		current.skipped = p.skipped
		if current.ip != p.ip || current.id() != id {
			return rebuildConflict("The source or destination has changed")
		}
		active, err := tx.Journal.ListOperationsForUID(ctx, q.uid, "", []string{"pending", "running"})
		if err != nil {
			return err
		}
		for _, other := range active {
			if other.Kind == "migrate-user" || (other.Kind == "rollout" || other.Kind == "prewarm-gateway") && other.Input["environmentRollout"] == true {
				return rebuildConflict("The owner already has an active migration or release rollout")
			}
		}
		input := maps.Clone(current.scope)
		input["source"], input["durableRebuild"], input["openclawVersion"], input["approvedDurableInputs"] = rebuildSource, true, q.build.OpenClawVersion, current.approval()
		origin := "operator"
		if q.wake != nil {
			input["wakeLease"] = map[string]any{"leaseId": q.wake.lease, "generation": q.wake.generation}
		}
		if q.environment || q.wake != nil {
			origin = "automatic"
		}
		out = map[string]any{"operationId": id, "sourceAssignmentEpoch": input["expectedSourceEpoch"], "acceptedAt": now}
		if dry {
			return nil
		}
		return tx.Journal.CreateOperation(ctx, map[string]any{"id": id, "kind": "migrate-user", "status": "pending", "origin": origin, "createdBy": q.actor, "createdAt": now, "steps": []any{}, "gatewayId": q.target, "inputUid": q.uid, "input": input})
	})
	return out, err
}
func handleReviewRebuild(deps *ServerDeps, owner, confirm bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.Store == nil {
			writeClientError(w, 503, "unavailable", "store is not configured")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		body, err := decodeJSONObjectBody(r)
		actor, ok := ActorFromRequest(r)
		q := rebuildSelection{uid: r.PathValue("uid"), actor: actor.UID, target: asString(body["toGatewayId"]), owner: owner}
		if owner {
			q.uid = actor.UID
		}
		id := asString(body["previewId"])
		if err != nil || !ok || q.actor == "" || !isValidAddressableID(q.uid) || len(q.uid) > 128 || !isValidGatewayID(q.target) || confirm && (len(body) != 4 || !previewIDPattern.MatchString(id)) || !confirm && len(body) != 3 || !sourceSHAPattern.MatchString(asString(body["sourceSha"])) || !digestPattern.MatchString(asString(body["manifestDigest"])) {
			writeClientError(w, 400, errInvalidRequest, "An exact target and immutable manifest digest are required")
			return
		}
		fail := func(err error) {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, 500, errInternalError, "Rebuild selection unavailable")
			}
		}
		ctx := r.Context()
		if confirm {
			prior, err := deps.Store.Journal.GetOperation(ctx, id)
			if err != nil {
				fail(err)
				return
			}
			if prior != nil {
				q.build = &ResolvedGatewayRelease{SourceSHA: asString(body["sourceSha"]), ManifestDigest: asString(body["manifestDigest"])}
				receipt, err := q.receipt(prior)
				if err != nil {
					fail(err)
					return
				}
				writeJSON(w, 202, receipt)
				return
			}
		}
		q.build, err = resolveRebuildRelease(ctx, deps, body)
		if err != nil {
			fail(err)
			return
		}
		if !confirm {
			p, err := q.preflight(ctx, deps)
			if err != nil {
				fail(err)
				return
			}
			writeJSON(w, 200, p.response(q.build.OpenClawVersion))
			return
		}
		input := MutationInput{Req: r, What: "confirm a reviewed durable rebuild", Why: "restore this owner on the selected immutable release", Target: map[string]any{"uid": q.uid, "gatewayId": q.target}, PreActionStatus: map[string]any{"previewId": id}, Mutation: map[string]any{"kind": "migrate-user", "source": rebuildSource, "selection": body, "uid": q.uid, "ownerRequested": owner}}
		respondMutationOutcome(w, r, deps.Auditor, input, 202, func() (bool, int, any, error) { _, err := q.confirm(ctx, deps, id, true); return false, 0, nil, err }, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			out, err := q.confirm(ctx, deps, id, false)
			return out, MutationClassification{}, err
		})
	}
}
