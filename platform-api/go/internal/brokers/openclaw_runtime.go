package brokers

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	mmPostIDRe           = regexp.MustCompile(`^[a-z0-9]{26}$`)
	redeemableWsPurposes = map[string]bool{"openclaw-ws": true, "voice-ws": true}
)

type OpenClawRuntimeStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetGatewayTicket(ctx context.Context, ticketID string) (*platformstate.GatewayTicket, error)
	CreateGatewayTicket(ctx context.Context, ticket platformstate.GatewayTicket) error
	DeleteGatewayTicket(ctx context.Context, ticketID, revision string) error
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
	GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error)
	ListWorkspaceChannels(ctx context.Context, scope platformstate.WorkspaceChannelScope) ([]platformstate.WorkspaceChannel, error)
}

type ActivityReceiptStore interface {
	Claim(ctx context.Context, gatewayID string, input map[string]any) (map[string]any, error)
	Read(ctx context.Context, gatewayID, eventKey string) (map[string]any, error)
	MarkPosted(ctx context.Context, gatewayID, eventKey, leaseToken, postID string, nowMs int64) error
	UpdateAttachment(ctx context.Context, gatewayID, eventKey, leaseToken string, attachment any, nowMs int64) error
	Commit(ctx context.Context, gatewayID, eventKey, leaseToken string, nowMs int64) error
}

type OpenClawRuntimeDeps struct {
	Store             OpenClawRuntimeStore
	Receipts          ActivityReceiptStore
	ResolveGatewayURL func(ctx context.Context, gatewayID string, root *platformstate.GatewayRoot) (string, error)
	NotifyFinalReply  func(ctx context.Context, gatewayID, uid string, payload map[string]any) error
	ReadModelAccess   func(ctx context.Context, uid string) (string, error)
	Now               func() time.Time
}

func slugFromAgentID(agentID string) (slug string, project string, ok bool) {
	if strings.HasPrefix(agentID, "coach-") {
		s := strings.TrimPrefix(agentID, "coach-")
		return s, "", workspaceSlugRe.MatchString(s)
	}
	if idx := strings.Index(agentID, "-project-"); idx > 0 {
		s := agentID[:idx]
		p := agentID[idx+len("-project-"):]
		return s, p, workspaceSlugRe.MatchString(s) && projectIDRe.MatchString(p)
	}
	return "", "", false
}

func NewOpenClawRuntimeHandler(deps OpenClawRuntimeDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /activity/conversation-access", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		uid := strings.TrimSpace(stringValue(body["uid"]))
		channelID := strings.TrimSpace(stringValue(body["channelId"]))
		threadRoot := strings.TrimSpace(stringValue(body["threadRootPostId"]))
		if uid == "" || strings.Contains(uid, "/") || !mmPostIDRe.MatchString(channelID) || (threadRoot != "" && !mmPostIDRe.MatchString(threadRoot)) {
			server.WriteError(w, http.StatusBadRequest, "invalid_activity_channel")
			return
		}
		user, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID || user.Slug == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		slug := *user.Slug
		w.Header().Set("Cache-Control", "no-store")
		scope := map[string]any{
			"gatewayId":       bound.GatewayID,
			"ownerUid":        user.UID,
			"workspaceSlug":   slug,
			"channelId":       channelID,
			"expectedAgentId": "coach-" + slug,
		}
		if includeMA, _ := body["includeModelAccess"].(bool); includeMA {
			var lockedModel any
			if deps.ReadModelAccess != nil {
				ma, merr := deps.ReadModelAccess(r.Context(), user.UID)
				if merr != nil {
					scope["error"] = "model_access_unavailable"
					server.WriteJSON(w, http.StatusServiceUnavailable, scope)
					return
				}
				if ma == "house_only" {
					lockedModel = "free-tier"
				}
			}
			scope["lockedModel"] = lockedModel
		}
		server.WriteJSON(w, http.StatusOK, scope)
	})

	mux.HandleFunc("POST /activity/run-control-access", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		uid := strings.TrimSpace(stringValue(body["uid"]))
		senderID := strings.TrimSpace(stringValue(body["senderId"]))
		channelID := strings.TrimSpace(stringValue(body["channelId"]))
		if !mmPostIDRe.MatchString(channelID) || (uid == "" && !mmPostIDRe.MatchString(senderID)) {
			server.WriteError(w, http.StatusBadRequest, "invalid_activity_channel")
			return
		}
		var caller *platformstate.PlatformUserRecord
		if senderID != "" {
			caller, _ = deps.Store.FindUserByMattermostUserID(r.Context(), senderID)
		} else {
			caller, _ = deps.Store.GetUser(r.Context(), uid)
		}
		if caller == nil || caller.Gateway == nil || caller.Gateway.GatewayID != bound.GatewayID || caller.Slug == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if senderID != "" && (caller.MattermostUserID == nil || *caller.MattermostUserID != senderID) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"authorized":     true,
			"uid":            caller.UID,
			"workspaceSlug":  *caller.Slug,
			"gatewayId":      bound.GatewayID,
			"callerMmUserId": caller.MattermostUserID,
		})
	})

	mux.HandleFunc("POST /users/gateway-id", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		uid := strings.TrimSpace(stringValue(body["uid"]))
		if uid == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		user, err := deps.Store.GetUser(r.Context(), uid)
		if err != nil || user == nil || user.Gateway == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if user.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"gatewayId": user.Gateway.GatewayID})
	})

	mux.HandleFunc("POST /ws/redeem", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		ticketID := strings.TrimSpace(stringValue(body["ticketId"]))
		if ticketID == "" {
			server.WriteError(w, http.StatusBadRequest, "ticketId required")
			return
		}
		purpose := strings.TrimSpace(stringValue(body["purpose"]))
		if purpose == "" {
			purpose = "openclaw-ws"
		}
		if !redeemableWsPurposes[purpose] {
			server.WriteError(w, http.StatusBadRequest, "unsupported ticket purpose")
			return
		}
		nowMs := nowFn().UnixMilli()
		ticket, err := deps.Store.GetGatewayTicket(r.Context(), ticketID)
		if err != nil || ticket == nil || ticket.UID == "" || ticket.ExpiresAt <= nowMs {
			w.Header().Set("Cache-Control", "no-store")
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ticketPurpose, _ := ticket.Grant["purpose"].(string)
		if ticketPurpose != purpose || ticket.GatewayID != bound.GatewayID {
			w.Header().Set("Cache-Control", "no-store")
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		user, err := deps.Store.GetUser(r.Context(), ticket.UID)
		if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID || user.Slug == nil {
			w.Header().Set("Cache-Control", "no-store")
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
		if err != nil || root == nil {
			server.WriteError(w, http.StatusBadGateway, "gateway-url-unresolved")
			return
		}
		gwURL := "ws://" + bound.GatewayID + ":18789"
		if deps.ResolveGatewayURL != nil {
			u, uerr := deps.ResolveGatewayURL(r.Context(), bound.GatewayID, root)
			if uerr != nil || u == "" {
				server.WriteError(w, http.StatusBadGateway, "gateway-url-unresolved")
				return
			}
			gwURL = u
		}
		if err := deps.Store.DeleteGatewayTicket(r.Context(), ticketID, ticket.Revision); err != nil {
			w.Header().Set("Cache-Control", "no-store")
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"uid":             ticket.UID,
			"gatewayId":       bound.GatewayID,
			"gatewayUrl":      gwURL,
			"expectedAgentId": "coach-" + *user.Slug,
		})
	})

	resolveAgentHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		slug, proj, valid := slugFromAgentID(agentID)
		if !valid {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		user, err := deps.Store.FindUserBySlug(r.Context(), slug)
		if err != nil || user == nil || user.Gateway == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if user.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		secID := "coachMattermost"
		if proj != "" {
			secID = "projectAgentMattermost-" + proj
		}
		sec, _ := deps.Store.GetUserSecret(r.Context(), user.UID, secID)
		var botUserID string
		var token string
		if sec != nil {
			token = sec.PersonalToken
			if sec.MattermostUserID != nil {
				botUserID = *sec.MattermostUserID
			}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"identity": map[string]any{
				"agentId":       agentID,
				"uid":           user.UID,
				"slug":          slug,
				"projectSlug":   proj,
				"coachMmUserId": botUserID,
				"coachToken":    token,
			},
		})
	}
	mux.HandleFunc("POST /activity/agent-identity", resolveAgentHandler)
	mux.HandleFunc("POST /activity/dispatch-context", resolveAgentHandler)
	mux.HandleFunc("POST /activity/session-context", resolveAgentHandler)

	mux.HandleFunc("POST /activity/channel-target", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		chID := strings.TrimSpace(stringValue(body["primaryChannelId"]))
		if !mmPostIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"target": map[string]any{
				"primaryChannelId": chID,
				"gatewayId":        bound.GatewayID,
			},
		})
	})

	mux.HandleFunc("POST /activity/conversation-target", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		convID := strings.TrimSpace(stringValue(body["conversationId"]))
		slug, _, valid := slugFromAgentID(agentID)
		if !valid || convID == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		user, err := deps.Store.FindUserBySlug(r.Context(), slug)
		if err != nil || user == nil || user.Gateway == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if user.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"target": map[string]any{
				"primaryChannelId": convID,
				"agentId":          agentID,
				"uid":              user.UID,
			},
		})
	})

	mux.HandleFunc("POST /activity/direct-conversation-target", func(w http.ResponseWriter, r *http.Request) {
		body, _ := server.ReadJSONMap(r)
		if _, ok := boundGatewayForBroker(w, r, body); !ok {
			return
		}
		server.WriteError(w, http.StatusForbidden, "forbidden")
	})

	mux.HandleFunc("POST /activity/channel-owner", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		chID := strings.TrimSpace(stringValue(body["channelId"]))
		if !mmPostIDRe.MatchString(chID) || bound.OwnerUID == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ownerUid": bound.OwnerUID})
	})

	mux.HandleFunc("POST /activity/user-by-mm", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		mmID := strings.TrimSpace(stringValue(body["mmUserId"]))
		if !mmPostIDRe.MatchString(mmID) {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		u, err := deps.Store.FindUserByMattermostUserID(r.Context(), mmID)
		if err != nil || u == nil || u.Gateway == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if u.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"uid": u.UID})
	})

	mux.HandleFunc("POST /activity/write-receipts/claim", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		if deps.Receipts == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "receipt_store_unavailable")
			return
		}
		claim, err := deps.Receipts.Claim(r.Context(), bound.GatewayID, body)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_receipt_claim")
			return
		}
		server.WriteJSON(w, http.StatusOK, claim)
	})

	mux.HandleFunc("POST /activity/write-receipts/read", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		eventKey := strings.TrimSpace(stringValue(body["eventKey"]))
		if eventKey == "" {
			server.WriteError(w, http.StatusBadRequest, "invalid_receipt_event_key")
			return
		}
		if deps.Receipts == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "receipt_store_unavailable")
			return
		}
		rec, err := deps.Receipts.Read(r.Context(), bound.GatewayID, eventKey)
		if err != nil || rec == nil {
			server.WriteError(w, http.StatusNotFound, "receipt_not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"receipt": rec})
	})

	mux.HandleFunc("POST /activity/write-receipts/mark-posted", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		eventKey := strings.TrimSpace(stringValue(body["eventKey"]))
		leaseToken := strings.TrimSpace(stringValue(body["leaseToken"]))
		postID := strings.TrimSpace(stringValue(body["postId"]))
		if eventKey == "" || leaseToken == "" || postID == "" || deps.Receipts == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_receipt_mark_posted")
			return
		}
		if err := deps.Receipts.MarkPosted(r.Context(), bound.GatewayID, eventKey, leaseToken, postID, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusConflict, "receipt_update_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /activity/write-receipts/attachment", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		eventKey := strings.TrimSpace(stringValue(body["eventKey"]))
		leaseToken := strings.TrimSpace(stringValue(body["leaseToken"]))
		if eventKey == "" || leaseToken == "" || body["attachment"] == nil || deps.Receipts == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_receipt_attachment")
			return
		}
		if err := deps.Receipts.UpdateAttachment(r.Context(), bound.GatewayID, eventKey, leaseToken, body["attachment"], nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusConflict, "receipt_update_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /activity/write-receipts/commit", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		eventKey := strings.TrimSpace(stringValue(body["eventKey"]))
		leaseToken := strings.TrimSpace(stringValue(body["leaseToken"]))
		if eventKey == "" || leaseToken == "" || deps.Receipts == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_receipt_commit")
			return
		}
		if err := deps.Receipts.Commit(r.Context(), bound.GatewayID, eventKey, leaseToken, nowFn().UnixMilli()); err != nil {
			server.WriteError(w, http.StatusConflict, "receipt_update_failed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /notifications/final-reply", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		delete(body, "gatewayId")
		agentID := strings.TrimSpace(stringValue(body["agentId"]))
		msgID := strings.TrimSpace(stringValue(body["messageId"]))
		if agentID == "" || msgID == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "invalid_final_reply")
			return
		}
		slug, _, valid := slugFromAgentID(agentID)
		if !valid {
			server.WriteError(w, http.StatusForbidden, "reply_binding_denied")
			return
		}
		user, err := deps.Store.FindUserBySlug(r.Context(), slug)
		if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusForbidden, "reply_binding_denied")
			return
		}
		if deps.NotifyFinalReply != nil {
			if err := deps.NotifyFinalReply(r.Context(), bound.GatewayID, user.UID, body); err != nil {
				server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error":     "reply_notification_unavailable",
					"retryable": true,
				})
				return
			}
		}
		server.WriteJSON(w, http.StatusAccepted, map[string]any{"accepted": true})
	})

	return mux
}
