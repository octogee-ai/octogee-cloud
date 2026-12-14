package internalroutes

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	uuidRe                 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	digitsRe               = regexp.MustCompile(`^\d+$`)
	coachAgentIDRe         = regexp.MustCompile(`^octogee-([a-z0-9]+(?:-[a-z0-9]+)*)-coach$`)
	safeAgentIDRe          = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	mmIDRe                 = regexp.MustCompile(`^[a-z0-9]{26}$`)
	validApprovalIDRe      = regexp.MustCompile(`^[A-Za-z0-9._-]{16,128}$`)
	validComputerInstRe    = regexp.MustCompile(`^(cluster:[0-9a-f-]{36}|gce-vm:\d+)$`)
	validParamsHashRe      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	validApprovalRequester = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,128}$`)
)

type GatewayVmContextStore interface {
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	ConsumeVmApproval(ctx context.Context, req VerifyVmApprovalInput) (map[string]any, error)
}

type VerifyVmApprovalInput struct {
	ApprovalID                 string
	ToolName                   string
	ExpectedComputerInstanceID string
	RequesterSenderID          string
	ParamsHash                 string
	GatewayID                  string
	AgentID                    string
	ExpectedOwnerUID           string
	ExpectedAgentAccountID     string
	ExpectedOwnerMMUserID      string
	PodUID                     string
	NowMs                      int64
}

type GatewayVmContextDeps struct {
	Store GatewayVmContextStore
	Now   func() time.Time
}

func mattermostAccountIDForAgent(agentID string) string {
	if slug := coachWorkspace(agentID); slug != "" {
		return slug + "-coach"
	}
	return ""
}

func resolveRunningRuntimeInstanceID(fleet *platformstate.FleetRegistryRecord, podUID string) string {
	if fleet == nil || fleet.Runtime == nil {
		return ""
	}
	if *fleet.Runtime == "cluster" {
		if !uuidRe.MatchString(podUID) || fleet.Kubernetes == nil {
			return ""
		}
		status, _ := fleet.Kubernetes["status"].(string)
		if status != "ready" || agentNumber(fleet.Kubernetes["totalPods"]) != 1 || agentNumber(fleet.Kubernetes["readyPods"]) != 1 {
			return ""
		}
		pods, _ := fleet.Kubernetes["pods"].([]any)
		if len(pods) != 1 {
			return ""
		}
		pod0, _ := pods[0].(map[string]any)
		if pod0 == nil || pod0["uid"] != podUID {
			return ""
		}
		return "cluster:" + podUID
	}
	if *fleet.Runtime == "gce-vm" && fleet.VM != nil {
		status, _ := fleet.VM["status"].(string)
		instID, _ := fleet.VM["instanceId"].(string)
		if status == "RUNNING" && digitsRe.MatchString(instID) {
			return "gce-vm:" + instID
		}
	}
	return ""
}

func resolveAssignedAgentOwner(ctx context.Context, store GatewayVmContextStore, gatewayID, agentID string) (*platformstate.PlatformUserRecord, bool) {
	slug := coachWorkspace(agentID)
	if slug == "" {
		return nil, false
	}

	users, err := store.ListUsersByGateway(ctx, gatewayID)
	if err != nil {
		return nil, false
	}
	var owner *platformstate.PlatformUserRecord
	for i := range users {
		if users[i].Slug != nil && *users[i].Slug == slug {
			owner = &users[i]
			break
		}
	}
	if !assignedOwner(owner, gatewayID, slug) {
		return nil, false
	}
	root, err := store.GetGatewayRoot(ctx, gatewayID)
	if err != nil || root == nil {
		return nil, false
	}
	if root.GatewayClass == "shared" {
		ws, err := store.GetWorkspace(ctx, slug)
		if err != nil || ws == nil || ws.OwnerUID != owner.UID {
			return nil, false
		}
	} else {
		if root.OwnerUID == nil || *root.OwnerUID != owner.UID || root.BuilderSlug == nil || *root.BuilderSlug != slug {
			return nil, false
		}
	}
	return owner, true
}

func NewGatewayVmContextHandler(deps GatewayVmContextDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent-context", func(w http.ResponseWriter, r *http.Request) {
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		body, _ := server.ReadJSONMap(r)
		agentID, _ := body["agentId"].(string)
		if agentID == "" {
			agentID = r.URL.Query().Get("agentId")
		}
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if coachWorkspace(agentID) == "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		owner, ok := resolveAssignedAgentOwner(r.Context(), deps.Store, bound.GatewayID, agentID)
		if !ok {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
		fleet, _ := deps.Store.GetFleetRegistry(r.Context(), bound.GatewayID)
		agentAccountID := mattermostAccountIDForAgent(agentID)
		if err != nil || root == nil || root.OwnerUID == nil || *root.OwnerUID != owner.UID || agentAccountID == "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		compInstID := resolveRunningRuntimeInstanceID(fleet, bound.PodUID)
		if root.DesiredStatus != "running" || compInstID == "" {
			server.WriteError(w, http.StatusConflict, "computer-unavailable")
			return
		}
		var ownerMM any
		if owner.MattermostUserID != nil && mmIDRe.MatchString(*owner.MattermostUserID) {
			ownerMM = *owner.MattermostUserID
		}
		resp := map[string]any{
			"gatewayId":             bound.GatewayID,
			"ownerUid":              owner.UID,
			"computerInstanceId":    compInstID,
			"agentAccountId":        agentAccountID,
			"ownerMattermostUserId": ownerMM,
		}
		if strings.HasPrefix(compInstID, "gce-vm:") {
			resp["vmInstanceId"] = strings.TrimPrefix(compInstID, "gce-vm:")
		}
		server.WriteJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST /verify-approval", func(w http.ResponseWriter, r *http.Request) {
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		body, _ := server.ReadJSONMap(r)
		agentID, _ := body["agentId"].(string)
		if !safeAgentIDRe.MatchString(agentID) {
			server.WriteError(w, http.StatusBadRequest, "valid agentId required")
			return
		}
		if coachWorkspace(agentID) == "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		approvalID, _ := body["approvalId"].(string)
		toolName, _ := body["toolName"].(string)
		expectedComp, _ := body["expectedComputerInstanceId"].(string)
		reqSender, _ := body["requesterSenderId"].(string)
		paramsHash, _ := body["paramsHash"].(string)
		if !validApprovalIDRe.MatchString(approvalID) ||
			(toolName != "computer" && toolName != "browser" && toolName != "nodes") ||
			!validComputerInstRe.MatchString(expectedComp) ||
			(reqSender != "" && !validApprovalRequester.MatchString(reqSender)) ||
			(paramsHash != "" && !validParamsHashRe.MatchString(paramsHash)) {
			server.WriteError(w, http.StatusBadRequest, "invalid_vm_approval_verification_input")
			return
		}
		owner, ok := resolveAssignedAgentOwner(r.Context(), deps.Store, bound.GatewayID, agentID)
		if !ok {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		agentAccountID := mattermostAccountIDForAgent(agentID)
		if agentAccountID == "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		ownerMM := ""
		if owner.MattermostUserID != nil && mmIDRe.MatchString(*owner.MattermostUserID) {
			ownerMM = *owner.MattermostUserID
		}
		nowMs := time.Now().UnixMilli()
		if deps.Now != nil {
			nowMs = deps.Now().UnixMilli()
		}
		decision, err := deps.Store.ConsumeVmApproval(r.Context(), VerifyVmApprovalInput{
			ApprovalID:                 approvalID,
			ToolName:                   toolName,
			ExpectedComputerInstanceID: expectedComp,
			RequesterSenderID:          reqSender,
			ParamsHash:                 paramsHash,
			GatewayID:                  bound.GatewayID,
			AgentID:                    agentID,
			ExpectedOwnerUID:           owner.UID,
			ExpectedAgentAccountID:     agentAccountID,
			ExpectedOwnerMMUserID:      ownerMM,
			PodUID:                     bound.PodUID,
			NowMs:                      nowMs,
		})
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "approval_verification_unavailable")
			return
		}
		server.WriteJSON(w, http.StatusOK, decision)
	})
	return mux
}
