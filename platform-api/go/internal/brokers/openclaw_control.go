package brokers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const OpenClawControlSessionTTLMs = 60 * 60 * 1000

var (
	controlUUIDRe    = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	controlPodSuffix = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,198}[a-z0-9])?$`)
)

type controlRows interface {
	GetControlTicket(context.Context, string) (*platformstate.ControlTicket, error)
	MarkControlTicketRedeemed(context.Context, string, int64) error
	GetControlSession(context.Context, string) (*platformstate.ControlSession, error)
	PutControlSession(context.Context, platformstate.ControlSession) error
}

type controlOperation func(publicroutes.UserGatewaysStore, controlRows) error

type OpenClawControlDeps struct {
	transaction func(context.Context, controlOperation) error
	Runtime     OpenClawRuntimeDeps
	LoadProfile func(ctx context.Context, uid string) (record, error)
}

func sha256ControlHash(val string) string {
	sum := sha256.Sum256([]byte(val))
	return hex.EncodeToString(sum[:])
}

func validControlBody(path string, b record) bool {
	if !controlUUIDRe.MatchString(strField(b, "sessionId")) {
		return false
	}
	switch path {
	case "/redeem":
		ticket := strField(b, "ticket")
		return len(b) == 4 && ticket != "" && len(ticket) <= 256
	case "/profile":
		return len(b) == 3 || len(b) == 5 && mmPostIDRe.MatchString(strField(b, "postId")) && mmPostIDRe.MatchString(strField(b, "channelId"))
	case "/mattermost/authorize":
		_, ok := b["requireActiveLedger"].(bool)
		return mmPostIDRe.MatchString(strField(b, "channelId")) && (len(b) == 4 || len(b) == 5 && ok)
	default:
		return len(b) == 3
	}
}

type controlAccess struct {
	uid, slug string
	expiresAt int64
	refusal   string
}

func (d OpenClawControlDeps) access(ctx context.Context, gw string, b record) (controlAccess, error) {
	runtime := d.Runtime
	now := time.Now()
	if runtime.Now != nil {
		now = runtime.Now()
	}
	sessionHash := sha256ControlHash("openclaw-control-session\x00" + strField(b, "sessionId"))
	ticket := strField(b, "ticket")
	redeem := ticket != ""
	// Read the owner's product entitlement outside the transaction. A change
	// of ownership invalidates the result before it can grant member access.
	var sizingOwner, sizingKey string
	if runtime.ReadSizingKey != nil {
		root, err := runtime.DB.Gateways.GetRoot(ctx, gw)
		if err != nil {
			return controlAccess{}, err
		}
		if publicroutes.PerUserControlIdentity(root) && val(root.OwnerUID) != "" {
			sizingOwner = *root.OwnerUID
			sizingKey, err = runtime.ReadSizingKey(ctx, sizingOwner)
			if err != nil {
				return controlAccess{}, err
			}
		}
	}
	var result controlAccess
	err := d.transaction(ctx, func(store publicroutes.UserGatewaysStore, rows controlRows) error {
		result = controlAccess{}
		deny := func(reason string) error { result.refusal = reason; return nil }
		session, err := rows.GetControlSession(ctx, sessionHash)
		if err != nil {
			return err
		}
		if redeem {
			t, err := rows.GetControlTicket(ctx, sha256ControlHash(ticket))
			if err != nil {
				return err
			}
			if session != nil || t == nil || t.RedeemedAt != nil || t.GatewayID != gw || t.ExpiresAt <= now.UnixMilli() || t.Grant["revisionId"] != gw || !nonempty(t.Grant, "workspaceSlug") || t.UID == "" {
				return deny("ticket-invalid")
			}
			result.uid, result.slug, result.expiresAt = t.UID, strField(t.Grant, "workspaceSlug"), now.UnixMilli()+OpenClawControlSessionTTLMs
		} else {
			if session == nil || session.GatewayID != gw || session.ExpiresAt <= now.UnixMilli() || session.AttachmentID != nil || session.Grant["revisionId"] != gw || !nonempty(session.Grant, "workspaceSlug") || session.UID == "" {
				return deny("session-invalid")
			}
			result.uid, result.slug = session.UID, strField(session.Grant, "workspaceSlug")
		}
		root, err := store.GetGatewayRoot(ctx, gw)
		if err != nil {
			return err
		}
		if !publicroutes.ControlUIAccessEnabled(root) || val(root.BuilderSlug) != result.slug || val(root.OwnerUID) == "" {
			return deny("capability-disabled")
		}
		owner := *root.OwnerUID
		user, err := store.GetUser(ctx, owner)
		if err != nil {
			return err
		}
		if !publicroutes.UserAssignedTo(user, gw, result.slug) {
			return deny("assignment-missing")
		}
		scope := publicroutes.GatewayWorkspaceScope{GatewayID: gw, OwnerUID: owner, WorkspaceSlug: result.slug}
		key := ""
		if owner == sizingOwner {
			key = sizingKey
		}
		principal, err := publicroutes.ResolvePrincipalAccess(ctx, store, scope, result.uid, key)
		if err != nil {
			return err
		}
		if !principal.Dashboard {
			result.refusal = "capability-disabled"
			return store.RecordAccessDenial(ctx, now.UnixMilli(), gw, &result.uid, principal.Reason, record{"actorUid": result.uid, "workspaceSlug": result.slug, "ownerUid": owner, "source": "system"})
		}
		a, err := store.GetGatewayAssignment(ctx, gw, owner)
		if err != nil {
			return err
		}
		if a != nil && (a.State == "quiescing" || a.State == "migrating") {
			return deny("workspace-not-serving")
		}
		if a == nil || a.State != "serving" {
			return deny("gateway-not-ready")
		}
		ready, err := publicroutes.ControlServing(ctx, store, root, now, redeem)
		if err != nil {
			return err
		}
		if !ready {
			return deny("gateway-not-ready")
		}
		if !redeem {
			return nil
		}
		if err := rows.MarkControlTicketRedeemed(ctx, sha256ControlHash(ticket), now.UnixMilli()); err != nil {
			return err
		}
		created := now.UnixMilli()
		return rows.PutControlSession(ctx, platformstate.ControlSession{SessionHash: sessionHash, UID: result.uid, GatewayID: gw, CreatedAt: &created, ExpiresAt: result.expiresAt, Grant: record{"workspaceSlug": result.slug, "revisionId": gw}})
	})
	var fence *platformstate.FenceMismatchError
	if redeem && errors.As(err, &fence) {
		return controlAccess{refusal: "ticket-invalid"}, nil
	}
	return result, err
}

func NewOpenClawControlBrokerHandler(deps OpenClawControlDeps) http.Handler {
	if deps.transaction == nil {
		deps.transaction = func(ctx context.Context, fn controlOperation) error {
			return deps.Runtime.DB.Transaction(ctx, platformstate.TransactionOptions{Label: "openclaw-control.access"}, func(tx *platformstate.Store) error {
				return fn(&publicroutes.UserGatewayStore{DB: tx}, tx.Access)
			})
		}
	}
	mux := http.NewServeMux()
	mux.Handle("POST /authorize", middleware.NewRateLimiter(1800, time.Minute, nil, nil).Middleware("gateway", http.HandlerFunc(deps.serve)))
	for _, path := range []string{"/redeem", "/profile", "/mattermost/authorize", "/mattermost/channels"} {
		mux.HandleFunc("POST "+path, deps.serve)
	}
	return mux
}

func (d OpenClawControlDeps) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	b, err := server.ReadJSONMap(r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			server.WriteError(w, 413, "request-too-large")
		} else {
			server.WriteError(w, 400, "invalid-request")
		}
		return
	}
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	gw := bound.GatewayID
	suffix, pod := strings.CutPrefix(bound.PodName, "octogee-gateway-"+gw+"-")
	warmSlot, isWarm := strings.CutPrefix(bound.PodName, "octogee-warm-")
	validPod := (pod && controlPodSuffix.MatchString(suffix)) || (isWarm && bound.PodUID != "" && controlPodSuffix.MatchString(warmSlot))
	if !ok || bound.Kind != "gateway" || !validPod || gw == "" || len(gw) > 32 || b["gatewayId"] != gw || b["revisionId"] != gw {
		server.WriteError(w, 403, "forbidden")
		return
	}
	path := r.URL.Path
	if !validControlBody(path, b) {
		server.WriteError(w, 400, "invalid-request")
		return
	}
	result, err := d.access(r.Context(), gw, b)
	if err != nil {
		server.WriteError(w, 503, "control-unavailable")
		return
	}
	if result.refusal != "" {
		switch {
		case result.refusal == "gateway-not-ready":
			server.WriteJSON(w, 409, record{"error": result.refusal, "retryable": true})
		case path == "/redeem":
			server.WriteError(w, 404, "ticket-invalid")
		case result.refusal == "session-invalid":
			server.WriteError(w, 404, result.refusal)
		default:
			server.WriteError(w, 403, result.refusal)
		}
		return
	}
	switch path {
	case "/redeem":
		server.WriteJSON(w, 200, record{"kind": "redeemable", "uid": result.uid, "gatewayId": gw, "workspaceSlug": result.slug, "revisionId": gw, "expiresAt": result.expiresAt})
	case "/authorize":
		w.WriteHeader(http.StatusNoContent)
	default:
		d.serveControlData(w, r, b, result)
	}
}
