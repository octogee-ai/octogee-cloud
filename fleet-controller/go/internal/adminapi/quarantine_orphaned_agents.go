package adminapi

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

var quarantineOpIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type QuarantineOrphanedAgentsRequest struct {
	GatewayID    string
	OwnerUID     string
	Slug         string
	TargetPodUID string
	OperationID  string
	DryRun       bool
}

func quarantinePreconditions(ctx context.Context, tx *platformstate.Store, id string) (QuarantineOrphanedAgentsRequest, error) {
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return QuarantineOrphanedAgentsRequest{}, err
	}
	if root == nil || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.RetireAfter != nil || root.OwnerUID == nil || root.BuilderSlug == nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated gateway is not eligible for orphaned agent quarantine"}}
	}
	ownerUID := strings.TrimSpace(*root.OwnerUID)
	slug := strings.TrimSpace(*root.BuilderSlug)
	if ownerUID == "" || slug == "" {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated gateway is missing owner metadata"}}
	}
	u, err := tx.Users.Get(ctx, ownerUID)
	if err != nil {
		return QuarantineOrphanedAgentsRequest{}, err
	}
	if u == nil {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated gateway owner not found"}}
	}
	if _, err := sharedComputerOwner(ctx, tx, u); err != nil {
		return QuarantineOrphanedAgentsRequest{}, err
	}
	assignments, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return QuarantineOrphanedAgentsRequest{}, err
	}
	if len(assignments) != 0 {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated gateway still has active assignments"}}
	}
	if u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || len(u.Home.HomeErasure) != 0 {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "owner has an active fence or erasure operation"}}
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return QuarantineOrphanedAgentsRequest{}, err
	}
	if rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || rt.VM["status"] != "RUNNING" {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated GCE VM gateway is not running"}}
	}
	instanceID := strings.TrimSpace(asString(rt.VM["instanceId"]))
	ip := strings.TrimSpace(asString(rt.VM["internalIp"]))
	if instanceID == "" || ip == "" {
		return QuarantineOrphanedAgentsRequest{}, &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated GCE VM endpoint metadata is incomplete"}}
	}
	return QuarantineOrphanedAgentsRequest{
		GatewayID:    id,
		OwnerUID:     ownerUID,
		Slug:         slug,
		TargetPodUID: compute.GatewayVMPodName(id, instanceID),
	}, nil
}

func handleQuarantineOrphanedAgents(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := r.PathValue("id")
		if !isValidGatewayID(id) {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "invalid gateway id")
			return
		}
		var body map[string]any
		if r.ContentLength != 0 {
			var err error
			body, err = decodeJSONObjectBody(r)
			if err != nil {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
				return
			}
		}
		for key := range body {
			if key != "operationId" {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "unexpected quarantine field")
				return
			}
		}
		var opID string
		if raw, exists := body["operationId"]; exists {
			s, ok := raw.(string)
			if !ok {
				writeClientError(w, http.StatusBadRequest, errInvalidRequest, "operationId must be a string")
				return
			}
			opID = strings.TrimSpace(s)
		}
		if opID == "" {
			opID = newUUIDLike()
		}
		if !quarantineOpIDPattern.MatchString(opID) {
			writeClientError(w, http.StatusBadRequest, errInvalidRequest, "invalid operationId")
			return
		}
		if deps.QuarantineOrphanedAgentsRPC == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "orphaned agent quarantine transport unavailable"})
			return
		}
		var req QuarantineOrphanedAgentsRequest
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.isolated.quarantine-orphaned-agents.check", ReadOnly: true}, func(tx *platformstate.Store) error {
			var pErr error
			req, pErr = quarantinePreconditions(ctx, tx, id)
			return pErr
		})
		if err != nil {
			if !RespondAuditOrRefusalError(w, err) {
				writeClientError(w, http.StatusInternalServerError, errInternalError, err.Error())
			}
			return
		}
		req.OperationID = opID
		dry := IsDryRunRequest(r)
		mutation := map[string]any{"kind": "quarantine-orphaned-agents", "gatewayId": id, "operationId": opID, "slug": req.Slug}
		if dry {
			req.DryRun = true
			reply, rErr := deps.QuarantineOrphanedAgentsRPC(ctx, req)
			if rErr != nil {
				if !RespondAuditOrRefusalError(w, rErr) {
					writeJSON(w, http.StatusConflict, map[string]any{"error": rErr.Error()})
				}
				return
			}
			mutation["wouldQuarantine"] = reply["wouldQuarantine"]
		}
		audit := MutationInput{
			Req:             r,
			What:            "quarantine orphaned detached prelaunch agent directories",
			Why:             "recover untouched prelaunch Builder home missing .octogee-prelaunch-anchors",
			Target:          map[string]any{"gatewayId": id, "ownerUid": req.OwnerUID, "slug": req.Slug},
			PreActionStatus: map[string]any{"gatewayId": id, "targetPodUid": req.TargetPodUID},
			Mutation:        mutation,
		}
		respondMutationOutcome(w, r, deps.Auditor, audit, http.StatusOK, nil, func(_ AuditClaim) (map[string]any, MutationClassification, error) {
			err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "admin.isolated.quarantine-orphaned-agents.recheck", ReadOnly: true}, func(tx *platformstate.Store) error {
				fresh, pErr := quarantinePreconditions(ctx, tx, id)
				if pErr != nil {
					return pErr
				}
				if fresh.OwnerUID != req.OwnerUID || fresh.Slug != req.Slug || fresh.TargetPodUID != req.TargetPodUID {
					return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "isolated gateway changed before quarantine"}}
				}
				return nil
			})
			if err != nil {
				return nil, MutationClassification{Outcome: "failed", Error: err.Error()}, err
			}
			req.DryRun = false
			reply, rErr := deps.QuarantineOrphanedAgentsRPC(ctx, req)
			if rErr != nil {
				refusal := &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": rErr.Error()}}
				return nil, MutationClassification{Outcome: "failed", Error: rErr.Error()}, refusal
			}
			out := map[string]any{
				"gatewayId":   id,
				"ownerUid":    req.OwnerUID,
				"slug":        req.Slug,
				"operationId": opID,
				"quarantined": reply["quarantined"],
			}
			if dir, ok := reply["quarantineDir"]; ok {
				out["quarantineDir"] = dir
			}
			return out, MutationClassification{Outcome: "completed"}, nil
		})
	}
}
