package adminapi

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type scalerWrite struct {
	expected     *int64
	replacements []map[string]any
}

func parseScalerWrite(v any) (scalerWrite, error) {
	var w scalerWrite
	data, _ := v.(map[string]any)
	seq, ok := data["expectedSequence"]
	if !ok {
		return w, errors.New("automationState.expectedSequence required")
	}
	if seq != nil {
		n, ok := parseJSONNumberInt64(seq)
		if !ok || n < 0 || n >= 9007199254740991 {
			return w, errors.New("invalid automation sequence")
		}
		w.expected = &n
	}
	pairs, ok := data["replacements"].([]any)
	if !ok && data["replacements"] != nil {
		return w, errors.New("invalid replacement list")
	}
	used := map[string]bool{}
	for _, v := range pairs {
		p, _ := v.(map[string]any)
		source, target := asString(p["sourceGatewayId"]), asString(p["targetGatewayId"])
		at, ok := parseJSONNumberInt64(p["updatedAt"])
		if !ok || at < 0 || at > 9007199254740991 || !isValidGatewayID(source) || !isValidGatewayID(target) || source == target || used[source] || used[target] {
			return w, errors.New("invalid or duplicate replacement pair")
		}
		used[source], used[target] = true, true
		w.replacements = append(w.replacements, map[string]any{"sourceGatewayId": source, "targetGatewayId": target, "updatedAt": at})
	}
	return w, nil
}
func (w scalerWrite) matches(cur *platformstate.SharedPoolScalerState) bool {
	if w.expected == nil {
		return cur == nil
	}
	return cur != nil && cur.ActionSequence == *w.expected
}
func (w scalerWrite) next() int64 {
	if w.expected == nil {
		return 1
	}
	return *w.expected + 1
}
func (w scalerWrite) put(ctx context.Context, tx *platformstate.Store, at int64, last map[string]any) error {
	cur, err := w.check(ctx, tx)
	if err != nil {
		return err
	}
	fence := &platformstate.SharedPoolScalerFence{ActionSequence: w.expected}
	if cur != nil {
		fence.Revision = cur.Revision
		if last == nil {
			last = cur.LastAction
		}
	}
	return tx.ControllerState.PutSharedPoolScaler(ctx, platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: w.next(), LastActionAt: &at, Replacements: w.replacements, LastAction: last, UpdatedAt: &at}, cur == nil, fence)
}

const scalerCreator = "glm-controller-shared-pool-scaler"
const scalerSource = "shared-pool-scaler"

var shardPattern = regexp.MustCompile(`^agent_store_\d{2,4}$`)

func scalerConflict(reason string) error {
	return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": reason, "code": "precondition-failed"}}
}
func sharedMember(root *platformstate.GatewayRoot) bool {
	return root != nil && isValidGatewayID(root.GatewayID) && root.GatewayClass == "shared" && root.OwnerUID == nil && root.BuilderSlug == nil && root.Allocation == nil && (root.DesiredStatus == "running" || root.DesiredStatus == "draining" || root.DesiredStatus == "paused")
}
func checkAssignmentCount(ctx context.Context, tx *platformstate.Store, id string, body map[string]any) error {
	v, ok := body["expectedAssignmentCount"]
	if !ok {
		return nil
	}
	count, ok := parseJSONNumberInt64(v)
	if !ok || count < 0 {
		return scalerConflict("invalid expectedAssignmentCount")
	}
	rows, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return err
	}
	if int64(len(rows)) != count {
		return scalerConflict("gateway assignment count changed")
	}
	return nil
}
func (w scalerWrite) check(ctx context.Context, tx *platformstate.Store) (*platformstate.SharedPoolScalerState, error) {
	cur, err := tx.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil {
		return nil, err
	}
	if !w.matches(cur) {
		return nil, scalerConflict("automation sequence conflict")
	}
	return cur, nil
}

func (w scalerWrite) add(ctx context.Context, tx *platformstate.Store, id, source, shard string, at int64) (string, error) {
	cur, err := w.check(ctx, tx)
	if err != nil {
		return "", err
	}
	var prev []map[string]any
	if cur != nil {
		prev = cur.Replacements
	}
	added := false
	for _, next := range w.replacements {
		if source != "" && next["sourceGatewayId"] == source && next["targetGatewayId"] == id {
			added = true
			continue
		}
		if len(prev) == 0 || helm.CanonicalFingerprint(prev[0]) != helm.CanonicalFingerprint(next) {
			return "", scalerConflict("unrelated replacement changed")
		}
		prev = prev[1:]
	}
	if len(prev) != 0 || added != (source != "") {
		return "", scalerConflict("missing replacement pair")
	}
	if source != "" {
		root, err := tx.Gateways.GetRoot(ctx, source)
		if err != nil {
			return "", err
		}
		if !sharedMember(root) {
			return "", scalerConflict("invalid replacement source")
		}
		if shard != "" && shard != effectiveShard(root.AgentStoreShardID) {
			return "", scalerConflict("replacement cell must match source")
		}
		if shard == "" {
			shard = ptrStringValue(root.AgentStoreShardID)
		}
	}
	return shard, w.put(ctx, tx, at, nil)
}

func handleFinishSharedReplacement(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("sourceGatewayId")
		body, err := decodeJSONObjectBody(r)
		seq, ok := parseJSONNumberInt64(body["expectedAutomationSequence"])
		departed := asString(body["departedGatewayId"])
		if err != nil || !ok || seq < 0 || seq >= 9007199254740991 || !isValidGatewayID(departed) || !isValidGatewayID(id) {
			writeJSON(w, 400, map[string]any{"error": "departedGatewayId and expectedAutomationSequence are required"})
			return
		}
		input := MutationInput{Req: r, What: "finish shared gateway replacement for automation", Why: "shared gateway automation: finish-replacement", Target: map[string]any{"gatewayId": id}, PreActionStatus: map[string]any{"automationSequence": seq}, Mutation: map[string]any{"kind": "finish-shared-gateway-replacement", "sourceGatewayId": id, "departedGatewayId": departed}}
		respondMutationOutcome(w, r, deps.Auditor, input, 200, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.shared-pool.finish-replacement"}, func(tx *platformstate.Store) error {
				state := scalerWrite{expected: &seq}
				cur, err := state.check(ctx, tx)
				if err != nil {
					return err
				}
				for _, pair := range cur.Replacements {
					if pair["sourceGatewayId"] == id && (departed == id || pair["targetGatewayId"] == departed) {
						continue
					}
					state.replacements = append(state.replacements, pair)
				}
				if len(state.replacements)+1 != len(cur.Replacements) {
					return scalerConflict("no matching replacement")
				}
				root, err := tx.Gateways.GetRoot(ctx, departed)
				if err != nil {
					return err
				}
				if root != nil {
					return scalerConflict("gateway still exists")
				}
				return state.put(ctx, tx, deps.Now().UnixMilli(), nil)
			})
			if err != nil {
				return nil, MutationClassification{}, err
			}
			return map[string]any{"sourceGatewayId": id, "automationSequence": seq + 1}, MutationClassification{Outcome: "completed"}, nil
		})
	}
}

var validSharedImage = regexp.MustCompile("^[a-f0-9]{7,40}(-oc[a-z0-9][a-z0-9.-]*)?(@sha256:[a-f0-9]{64})?$")

func completeSharedAdd(ctx context.Context, tx *platformstate.Store, id, opID string, started, now int64) error {
	op, err := tx.Journal.GetOperation(ctx, opID)
	if err != nil {
		return err
	}
	if op == nil || op.Kind != "add-gateway" || op.Status != "running" || ptrStringValue(op.CreatedBy) != scalerCreator || ptrStringValue(op.GatewayID) != id || !sharedGwPattern.MatchString(id) || op.Input["gatewayId"] != id || op.Input["source"] != scalerSource || !validSharedImage.MatchString(asString(op.Input["imageTag"])) {
		return scalerConflict("operation is not a running automation add of this shared gateway")
	}
	if op.StartedAt == nil || *op.StartedAt >= started {
		return scalerConflict("operation was not claimed by a previous fleet controller")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if !sharedMember(root) || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return scalerConflict("shared gateway is not running its desired release")
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if rt == nil || rt.Release != root.DesiredRelease || rt.Lifecycle != "serving" || rt.Heartbeat["status"] != "ready" {
		return scalerConflict("shared gateway runtime is not serving its live release")
	}
	first, err := tx.Gateways.GetRelease(ctx, id, 1)
	if err != nil {
		return err
	}
	live, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	if first == nil || live == nil || first.Payload["imageTag"] != op.Input["imageTag"] {
		return scalerConflict("missing shared gateway release proof")
	}
	tag := asString(live.Payload["imageTag"])
	ref, _, _ := strings.Cut(tag, "@")
	if !validSharedImage.MatchString(tag) || rt.Helm["imageTag"] != tag || rt.Heartbeat["version"] != tag && rt.Heartbeat["version"] != ref {
		return scalerConflict("shared gateway runtime is not ready on the added image")
	}
	if op.Output == nil {
		op.Output = map[string]any{}
	}
	op.Output["mintRecovery"] = "healthy-slot-runtime"
	for _, raw := range op.Steps {
		if step, ok := raw.(map[string]any); ok && step["status"] == "running" {
			step["status"] = "done"
			step["completedAt"] = now
		}
	}
	return tx.Journal.PatchOperation(ctx, opID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "output": op.Output, "steps": op.Steps}, &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"running"}, HasStartedAt: true, StartedAt: op.StartedAt})
}

func handleCompleteSharedAdd(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if deps.ControllerStartedAt <= 0 {
			writeJSON(w, 501, map[string]any{"error": "controller start time unavailable"})
			return
		}
		id, opID := r.PathValue("id"), r.PathValue("operationId")
		ctx := r.Context()
		target := map[string]any{"gatewayId": id, "operationId": opID}
		input := MutationInput{Req: r, What: "complete interrupted shared gateway add", Why: "shared gateway runtime is serving and ready on the image it was added with", Target: target, PreActionStatus: map[string]any{"status": "running"}, Mutation: map[string]any{"kind": "complete-shared-gateway-add", "gatewayId": id, "operationId": opID}}
		respondMutationOutcome(w, r, deps.Auditor, input, 200, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.shared-pool.complete-add"}, func(tx *platformstate.Store) error {
				return completeSharedAdd(ctx, tx, id, opID, deps.ControllerStartedAt, deps.Now().UnixMilli())
			})
			return target, MutationClassification{}, err
		})
	}
}

func protectNativeReturn(ctx context.Context, tx *platformstate.Store, id, side string) error {
	scaler, err := tx.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil || scaler == nil {
		return err
	}
	for _, pair := range scaler.Replacements {
		if pair[side] != id {
			continue
		}
		source := asString(pair["sourceGatewayId"])
		ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		if err != nil {
			return err
		}
		for _, op := range ops {
			if op.Input["toGatewayId"] == source && op.SchedulerHandoff["forwardRecovery"] != nil {
				return scalerConflict("gateway has an active Native return drain")
			}
		}
	}
	return nil
}
