package fleetbroker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func scheduleRestoreOperationID(gw, uid string, epoch int64, podUID string) string {
	var key bytes.Buffer
	enc := json.NewEncoder(&key)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]any{gw, uid, epoch, podUID})
	sum := sha256.Sum256(bytes.TrimSuffix(key.Bytes(), []byte("\n")))
	return "restore-" + hex.EncodeToString(sum[:])[:32]
}

func scheduleRestore(ctx context.Context, tx FleetBrokerStore, b middleware.BoundTenant, uid string, epoch, now int64) (map[string]any, string, error) {
	gw := b.GatewayID
	root, err := tx.GetGatewayRoot(ctx, gw)
	if err != nil || root == nil {
		return nil, "gateway_missing", err
	}
	u, err := tx.GetUser(ctx, uid)
	if err != nil || u == nil {
		return nil, "user_missing", err
	}
	assignment, err := tx.GetAssignment(ctx, gw, uid)
	if err != nil || assignment == nil {
		return nil, "assignment_missing", err
	}
	rt, err := tx.GetFleetRegistry(ctx, gw)
	if err != nil {
		return nil, "", err
	}
	if reason := writerRefusal(root, rt, b, now); reason != "" {
		return nil, reason, nil
	}
	if u.Slug == nil || *u.Slug == "" || u.Gateway == nil || u.Gateway.GatewayID != gw || assignment.Slug != *u.Slug || int64(assignment.Epoch) != epoch {
		return nil, "assignment_not_owned", nil
	}
	if root.GatewayClass != "shared" {
		return nil, "gateway_not_shared", nil
	}
	if assignment.State != "serving" {
		return nil, "assignment_not_serving", nil
	}
	if fenced, err := checkpointFenced(ctx, tx, u, true); err != nil || fenced {
		return nil, "user_fenced", err
	}
	transfers, err := tx.ListUnrestoredScheduleTransfers(ctx)
	if err != nil {
		return nil, "", err
	}
	for _, t := range transfers {
		if t.UID == uid {
			return nil, "schedule_transfer_unresolved", nil
		}
	}
	last := u.ScheduleCheckpoint
	stored, _ := last["snapshot"].(map[string]any)
	recorded := parseSchedule(stored)
	if last["gatewayId"] != gw || !sameInt(last["assignmentEpoch"], epoch) || last["podUid"] == b.PodUID ||
		recorded == nil || len(recorded["jobs"].([]any)) == 0 || !schedulesOwnedBy(recorded, *u.Slug) {
		return nil, "nothing_to_restore", nil
	}
	delete(recorded, "retainedJobIds")
	recorded["operationId"] = scheduleRestoreOperationID(gw, uid, epoch, b.PodUID)
	return recorded, "", nil
}

func handleScheduleRestore(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	b, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	if b.PodUID == "" || b.PodName == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	uid, uidOK := body["uid"].(string)
	epoch, epochOK := integer(body["assignmentEpoch"])
	if _, number := body["assignmentEpoch"].(json.Number); !uidOK || !epochOK || !number {
		server.WriteError(w, 400, "invalid_schedule_restore")
		return
	}
	var snapshot map[string]any
	var reason string
	err = deps.Store.Transaction(r.Context(), "gateway-schedule-checkpoint.restore", func(tx FleetBrokerStore) error {
		var e error
		snapshot, reason, e = scheduleRestore(r.Context(), tx, b, uid, epoch, now().UnixMilli())
		return e
	})
	if err != nil {
		server.WriteError(w, 502, "checkpoint_store_unavailable")
		return
	}
	if reason != "" {
		if deps.Logger != nil {
			deps.Logger.Warn("schedule restore refused", servicelogger.Fields{"gatewayId": b.GatewayID, "uid": uid, "podName": b.PodName, "reason": reason})
		}
		server.WriteJSON(w, 409, map[string]any{"error": "schedule_restore_refused", "reason": reason})
		return
	}
	server.WriteJSON(w, 200, map[string]any{"snapshot": snapshot})
}
