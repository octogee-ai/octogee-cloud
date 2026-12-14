package publicroutes

import (
	"context"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type ToolConversationClaim struct {
	GatewayID        string
	UID              string
	ChannelID        string
	Purpose          string
	ThreadRootPostID string
}

type WorkspaceNativeAccessDeps struct {
	Store                   UserGatewaysStore
	ReadSizingKey           func(ctx context.Context, uid string) (string, error)
	VerifyToken             middleware.TokenVerifier
	ResolveToolConversation func(ctx context.Context, claim ToolConversationClaim) (map[string]any, error)
	UserAccessLimiter       *middleware.RateLimiter
	ToolConvLimiter         *middleware.RateLimiter
}

func validBoundedUID(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || s == "" || len(s) > 128 || strings.Contains(s, "/") {
		return "", false
	}
	return s, true
}

func exactAllowedKeys(m map[string]any, allowed map[string]bool) bool {
	for k := range m {
		if !allowed[k] {
			return false
		}
	}
	return true
}

func NewWorkspaceNativeAccessHandler(deps WorkspaceNativeAccessDeps) http.Handler {
	mux := http.NewServeMux()
	wsAccessAllowedKeys := map[string]bool{"gatewayId": true, "targetUid": true}

	wsAccessHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, hasBound := middleware.BoundTenantFromContext(r.Context())
		if !hasBound || bound.Kind != "gateway" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || !exactAllowedKeys(body, wsAccessAllowedKeys) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		gwID, _ := body["gatewayId"].(string)
		if !validGatewayIDRe.MatchString(gwID) || gwID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		var targetUID string
		if rawTarget, hasTarget := body["targetUid"]; hasTarget && rawTarget != nil {
			parsed, ok := validBoundedUID(rawTarget)
			if !ok {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			targetUID = parsed
		}
		user, hasUser := middleware.AuthUserFromContext(r.Context())
		if !hasUser || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), gwID)
		if err != nil || root == nil || root.BuilderSlug == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		scope, err := WorkspaceScopeFor(r.Context(), deps.Store, root, *root.BuilderSlug, true)
		if err != nil || scope == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		var sizingKey string
		if deps.ReadSizingKey != nil && PerUserControlIdentity(root) {
			sizingKey, _ = deps.ReadSizingKey(r.Context(), scope.OwnerUID)
		}
		if !PerUserControlIdentity(root) || sizingKey == "" {
			server.WriteError(w, http.StatusForbidden, "builder_workspace_required")
			return
		}
		access, err := ResolvePrincipalAccess(r.Context(), deps.Store, *scope, user.UID, sizingKey)
		if err != nil || access.Kind == "denied" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		assign, err := deps.Store.GetGatewayAssignment(r.Context(), gwID, scope.OwnerUID)
		var assignState string
		if err == nil && assign != nil {
			assignState = assign.State
		}
		if assignState == "quiescing" || assignState == "migrating" {
			server.WriteError(w, http.StatusForbidden, "workspace_not_serving")
			return
		}
		if assignState != "serving" {
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error":     "workspace_not_serving",
				"retryable": true,
			})
			return
		}
		if targetUID != "" && targetUID != scope.OwnerUID {
			mem, merr := deps.Store.GetWorkspaceMember(r.Context(), scope.WorkspaceSlug, targetUID)
			if merr != nil || !IsCanonicalWorkspaceMembership(mem) {
				server.WriteError(w, http.StatusNotFound, "member_not_found")
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		out := map[string]any{
			"uid":           user.UID,
			"gatewayId":     gwID,
			"workspaceSlug": scope.WorkspaceSlug,
		}
		if targetUID != "" {
			out["targetUid"] = targetUID
		}
		server.WriteJSON(w, http.StatusOK, out)
	})

	wsWrapped := http.Handler(wsAccessHandler)
	if deps.UserAccessLimiter != nil {
		wsWrapped = deps.UserAccessLimiter.Middleware("user", wsWrapped)
	}
	wsWrapped = middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, wsWrapped))
	mux.Handle("POST /workspace-access", wsWrapped)

	toolAllowedKeys := map[string]bool{
		"gatewayId":        true,
		"uid":              true,
		"channelId":        true,
		"purpose":          true,
		"threadRootPostId": true,
	}
	toolHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, hasBound := middleware.BoundTenantFromContext(r.Context())
		if !hasBound || bound.Kind != "gateway" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil || !exactAllowedKeys(body, toolAllowedKeys) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		gwID, _ := body["gatewayId"].(string)
		uid, okUID := validBoundedUID(body["uid"])
		chID, _ := body["channelId"].(string)
		purpose, _ := body["purpose"].(string)
		if !validGatewayIDRe.MatchString(gwID) || gwID != bound.GatewayID || !okUID || !commandMMIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		var threadRoot string
		switch purpose {
		case "control", "channel-tools":
			if _, hasRoot := body["threadRootPostId"]; hasRoot {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		case "conversation":
			rootStr, _ := body["threadRootPostId"].(string)
			if !commandMMIDRe.MatchString(rootStr) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			threadRoot = rootStr
		default:
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.ResolveToolConversation == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		ctxMap, err := deps.ResolveToolConversation(r.Context(), ToolConversationClaim{
			GatewayID:        gwID,
			UID:              uid,
			ChannelID:        chID,
			Purpose:          purpose,
			ThreadRootPostID: threadRoot,
		})
		if err != nil || ctxMap == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, ctxMap)
	})

	toolWrapped := http.Handler(toolHandler)
	if deps.ToolConvLimiter != nil {
		toolWrapped = deps.ToolConvLimiter.Middleware("gateway", toolWrapped)
	}
	mux.Handle("POST /tool-conversation", toolWrapped)
	return mux
}

var _ = platformstate.GatewayRoot{}
