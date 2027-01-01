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

type OpenClawRuntimeDeps struct {
	ReadSizingKey     func(context.Context, string) (string, error)
	MMInternalURL     string
	MMHTTPClient      *http.Client
	ModelLabels       map[string]string
	Store             OpenClawRuntimeStore
	DB                *platformstate.Store
	ResolveGatewayURL func(ctx context.Context, gatewayID string, root *platformstate.GatewayRoot) (string, error)
	NotifyFinalReply  func(ctx context.Context, gatewayID, uid string, payload map[string]any) error
	ReadModelAccess   func(ctx context.Context, uid string) (string, error)
	TurnVerifier      *TurnVerifier
	Now               func() time.Time
}

func NewOpenClawRuntimeHandler(deps OpenClawRuntimeDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.HandleFunc("POST /activity/conversation-access", func(w http.ResponseWriter, r *http.Request) { deps.accessRoute(w, r, false) })
	mux.HandleFunc("POST /activity/run-control-access", func(w http.ResponseWriter, r *http.Request) { deps.accessRoute(w, r, true) })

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
		if user.Gateway.GatewayID != bound.GatewayID || !sharedAssignmentAllowsBroker(r.Context(), deps.Store, bound, user) {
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
		w.Header().Set("Cache-Control", "no-store")
		deps.redeem(w, r.Context(), ticketID, bound, purpose, nowFn)
	})

	for _, action := range []string{"agent-identity", "dispatch-context", "session-context", "channel-target", "conversation-target", "direct-conversation-target", "channel-owner"} {
		mux.HandleFunc("POST /activity/"+action, func(w http.ResponseWriter, r *http.Request) { deps.activityRoute(w, r, action) })
	}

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
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		if u == nil || u.Gateway == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if u.Gateway.GatewayID != bound.GatewayID || !sharedAssignmentAllowsBroker(r.Context(), deps.Store, bound, u) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"uid": u.UID})
	})

	for _, action := range []string{"claim", "read", "mark-posted", "attachment", "commit"} {
		mux.HandleFunc("POST /activity/write-receipts/"+action, func(w http.ResponseWriter, r *http.Request) { deps.receiptRoute(w, r, action) })
	}

	mux.HandleFunc("POST /notifications/final-reply", deps.finalReply)
	return mux
}
