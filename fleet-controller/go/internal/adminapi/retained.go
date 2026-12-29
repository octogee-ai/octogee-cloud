package adminapi

import (
	"context"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func retainedState(ctx context.Context, tx *platformstate.Store, uid string) (map[string]any, error) {
	user, err := tx.Users.Get(ctx, uid)
	if err != nil || user == nil {
		return nil, err
	}
	roots, err := tx.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "isolated", OwnerUID: uid})
	if err != nil {
		return nil, err
	}
	gateways, runtimes := []map[string]any{}, []map[string]any{}
	for _, root := range roots {
		if root.DesiredStatus == "retired" {
			continue
		}
		id := root.GatewayID
		assignments, err := tx.Gateways.ListAssignments(ctx, id, 0)
		if err != nil {
			return nil, err
		}
		gateway := map[string]any{"gatewayId": id, "gatewayClass": root.GatewayClass, "desiredStatus": root.DesiredStatus, "ownerUid": root.OwnerUID, "liveRelease": root.LiveRelease, "assignmentCount": len(assignments), "allocation": nil}
		if a := root.Allocation; a != nil {
			gateway["allocation"] = map[string]any{"leaseId": a.LeaseID, "generation": a.Generation, "claimedByUid": a.ClaimedByUID}
		}
		gateways = append(gateways, gateway)
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		runtime := map[string]any{"gatewayId": id}
		if rt != nil {
			runtime["vm"] = fields(rt.VM, "instanceName", "status")
		}
		runtimes = append(runtimes, runtime)
	}
	customer := map[string]any{"uid": user.UID, "activationLease": fields(user.ActivationLease, "targetGatewayId", "leaseId", "generation", "status")}
	if user.Gateway != nil {
		customer["gateway"] = map[string]any{"gatewayId": user.Gateway.GatewayID}
	}
	return map[string]any{"user": customer, "gateways": gateways, "runtimes": runtimes}, nil
}

func handleRetainedRelease(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var snapshot map[string]any
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.retained-release", ReadOnly: true}, func(tx *platformstate.Store) error {
			var e error
			snapshot, e = retainedState(ctx, tx, r.PathValue("uid"))
			return e
		})
		if err != nil {
			writeClientError(w, 500, errInternalError, err.Error())
			return
		}
		if snapshot == nil {
			writeJSON(w, 404, map[string]any{"error": "Unknown user"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, snapshot)
	}
}
