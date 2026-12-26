package publicroutes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	OpenClawControlTicketTTL = 120 * time.Second
	maxWorkspaceStatusSlugs  = 50
)

var (
	validGatewayIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	usernameSlugRe   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

type UserGatewaysStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	ListGatewayRootsByOwner(ctx context.Context, ownerUID string) ([]platformstate.GatewayRoot, error)
	GetGatewayRelease(ctx context.Context, gatewayID string, release int) (*platformstate.GatewayRelease, error)
	GetGatewayAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	ListWorkspaceMembersForUID(ctx context.Context, uid string) ([]platformstate.WorkspaceMember, error)
	GetWorkspaceMember(ctx context.Context, workspaceSlug, uid string) (*platformstate.WorkspaceMember, error)
	ListProjectMembersForUID(ctx context.Context, uid string) ([]string, error)
	CreateControlTicket(ctx context.Context, ticket platformstate.ControlTicket) error
	RecordAccessDenial(ctx context.Context, at int64, gatewayID string, uid *string, reason string, detail map[string]any) error
}

type UserGatewaysDeps struct {
	Store         UserGatewaysStore
	FeaturePolicy *FeaturePolicy
	VerifyToken   middleware.TokenVerifier
	ReadSizingKey func(ctx context.Context, uid string) (string, error)
	APIPublicURL  string
	ListLimiter   *middleware.RateLimiter
	Now           func() time.Time
}

type GatewayWorkspaceScope struct {
	GatewayID     string
	WorkspaceSlug string
	OwnerUID      string
}

type PrincipalAccess struct {
	Kind                string
	Reason              string
	Dashboard           bool
	WorkspaceManagement bool
}

func IsCanonicalWorkspaceMembership(m *platformstate.WorkspaceMember) bool {
	if m == nil || m.CanonicalSource == nil || m.CanonicalState == nil {
		return false
	}
	if *m.CanonicalSource != "mattermost-general" || *m.CanonicalState != "active" {
		return false
	}
	return m.MattermostChannelID != nil && *m.MattermostChannelID != "" &&
		m.MattermostUserID != nil && *m.MattermostUserID != ""
}

func UserAssignedTo(u *platformstate.PlatformUserRecord, gatewayID, workspaceSlug string) bool {
	return u != nil && u.Gateway != nil && u.Gateway.GatewayID == gatewayID &&
		u.Slug != nil && *u.Slug == workspaceSlug
}

func ResolveGatewayClass(root *platformstate.GatewayRoot) string {
	if root == nil {
		return "shared"
	}
	if root.GatewayClass == "isolated" || root.GatewayClass == "shared" {
		return root.GatewayClass
	}
	if root.Profile != nil && *root.Profile != "" {
		return "isolated"
	}
	if root.ImageProfile == "isolated" {
		return "isolated"
	}
	return "shared"
}

func ControlUIAccessEnabled(root *platformstate.GatewayRoot) bool {
	if ResolveGatewayClass(root) != "isolated" {
		return false
	}
	if root.BuilderAccess == nil {
		return false
	}
	enabled, _ := root.BuilderAccess["controlUiEnabled"].(bool)
	return enabled
}

func PerUserControlIdentity(root *platformstate.GatewayRoot) bool {
	if root == nil || ResolveGatewayClass(root) != "isolated" || root.BuilderAccess == nil {
		return false
	}
	ci, _ := root.BuilderAccess["controlIdentity"].(string)
	return ci == "per-user"
}

func WorkspaceScopeFor(ctx context.Context, store UserGatewaysStore, root *platformstate.GatewayRoot, workspaceSlug string, requireCurrentOwner bool) (*GatewayWorkspaceScope, error) {
	if root == nil || workspaceSlug == "" {
		return nil, nil
	}
	if ResolveGatewayClass(root) == "shared" {
		ws, err := store.GetWorkspace(ctx, workspaceSlug)
		if err != nil || ws == nil || ws.OwnerUID == "" {
			return nil, err
		}
		owner, err := store.GetUser(ctx, ws.OwnerUID)
		if err != nil || !UserAssignedTo(owner, root.GatewayID, workspaceSlug) {
			return nil, err
		}
		return &GatewayWorkspaceScope{GatewayID: root.GatewayID, WorkspaceSlug: workspaceSlug, OwnerUID: ws.OwnerUID}, nil
	}
	if root.OwnerUID == nil || *root.OwnerUID == "" || root.BuilderSlug == nil || *root.BuilderSlug != workspaceSlug {
		return nil, nil
	}
	if !requireCurrentOwner {
		return &GatewayWorkspaceScope{GatewayID: root.GatewayID, WorkspaceSlug: workspaceSlug, OwnerUID: *root.OwnerUID}, nil
	}
	owner, err := store.GetUser(ctx, *root.OwnerUID)
	if err != nil || !UserAssignedTo(owner, root.GatewayID, workspaceSlug) {
		return nil, err
	}
	return &GatewayWorkspaceScope{GatewayID: root.GatewayID, WorkspaceSlug: workspaceSlug, OwnerUID: *root.OwnerUID}, nil
}

func ResolvePrincipalAccess(ctx context.Context, store UserGatewaysStore, scope GatewayWorkspaceScope, uid string, ownerSizingKey string) (PrincipalAccess, error) {
	if scope.OwnerUID == uid {
		return PrincipalAccess{Kind: "owner", Dashboard: true, WorkspaceManagement: true}, nil
	}
	member, err := store.GetWorkspaceMember(ctx, scope.WorkspaceSlug, uid)
	if err != nil {
		return PrincipalAccess{Kind: "denied", Reason: "membership_required"}, err
	}
	if !IsCanonicalWorkspaceMembership(member) {
		return PrincipalAccess{Kind: "denied", Reason: "membership_required"}, nil
	}
	root, err := store.GetGatewayRoot(ctx, scope.GatewayID)
	if err != nil {
		return PrincipalAccess{Kind: "denied", Reason: "identity_required"}, err
	}
	ws, err := store.GetWorkspace(ctx, scope.WorkspaceSlug)
	if err != nil || ws == nil || ws.OwnerUID != scope.OwnerUID {
		return PrincipalAccess{Kind: "denied", Reason: "identity_required"}, err
	}
	if !PerUserControlIdentity(root) || ownerSizingKey == "" {
		return PrincipalAccess{Kind: "denied", Reason: "identity_required"}, nil
	}
	return PrincipalAccess{Kind: "member", Dashboard: true, WorkspaceManagement: false}, nil
}

func MintOpenClawControlTicket(ctx context.Context, store UserGatewaysStore, uid, gatewayID, workspaceSlug, revisionID string, now time.Time) (string, int64, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", 0, err
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(ticket))
	ticketHash := hex.EncodeToString(sum[:])
	nowMs := now.UnixMilli()
	expiresAt := now.Add(OpenClawControlTicketTTL).UnixMilli()
	err := store.CreateControlTicket(ctx, platformstate.ControlTicket{
		TicketHash: ticketHash,
		GatewayID:  gatewayID,
		UID:        uid,
		CreatedAt:  nowMs,
		ExpiresAt:  expiresAt,
		Grant: map[string]any{
			"workspaceSlug": workspaceSlug,
			"revisionId":    revisionID,
		},
	})
	if err != nil {
		return "", 0, err
	}
	return ticket, expiresAt, nil
}

type OwnerControlUILaunchResult struct {
	Kind      string
	GatewayID string
	LaunchURL string
	ExpiresAt int64
}

func MintOwnerControlUILaunch(ctx context.Context, store UserGatewaysStore, uid, apiPublicURL string, now time.Time) (OwnerControlUILaunchResult, error) {
	user, err := store.GetUser(ctx, uid)
	if err != nil {
		return OwnerControlUILaunchResult{}, err
	}
	if user == nil || user.Slug == nil || *user.Slug == "" || user.Gateway == nil || user.Gateway.GatewayID == "" {
		return OwnerControlUILaunchResult{Kind: "no-gateway"}, nil
	}
	gwID := user.Gateway.GatewayID
	root, err := store.GetGatewayRoot(ctx, gwID)
	if err != nil {
		return OwnerControlUILaunchResult{}, err
	}
	if root == nil {
		return OwnerControlUILaunchResult{Kind: "not-ready"}, nil
	}
	if ResolveGatewayClass(root) == "shared" {
		return OwnerControlUILaunchResult{Kind: "shared-gateway"}, nil
	}
	if root.OwnerUID == nil || *root.OwnerUID != uid {
		return OwnerControlUILaunchResult{Kind: "not-owner"}, nil
	}
	if !ControlUIAccessEnabled(root) {
		return OwnerControlUILaunchResult{Kind: "capability-disabled"}, nil
	}
	grant, err := issueLaunch(ctx, store, GatewayWorkspaceScope{GatewayID: gwID, WorkspaceSlug: *user.Slug, OwnerUID: uid}, uid, "", now)
	if err != nil {
		return OwnerControlUILaunchResult{}, err
	}
	if grant.refusal == "not-found" {
		grant.refusal = "not-owner"
	}
	if grant.refusal != "" {
		return OwnerControlUILaunchResult{Kind: grant.refusal}, nil
	}
	base := strings.TrimRight(strings.TrimSpace(apiPublicURL), "/")
	return OwnerControlUILaunchResult{
		Kind:      "launch",
		GatewayID: gwID,
		LaunchURL: base + "/g/" + gwID + "/openclaw/launch/" + grant.ticket,
		ExpiresAt: grant.expiresAt,
	}, nil
}

func NewUserGatewaysHandler(deps UserGatewaysDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	apiOrigin := strings.TrimRight(strings.TrimSpace(deps.APIPublicURL), "/")
	if apiOrigin == "" {
		apiOrigin = strings.TrimRight(strings.TrimSpace(os.Getenv("API_PUBLIC_URL")), "/")
	}

	meHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		gateways, err := listIsolatedGatewaysForUser(r.Context(), deps, user.UID)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "gateway_list_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"gateways": gateways})
	})

	statusHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		slugs, errMsg := parseRequestedWorkspaceSlugs(r.URL.Query().Get("slugs"), r.URL.Query().Has("slugs"))
		if errMsg != "" {
			server.WriteError(w, http.StatusBadRequest, errMsg)
			return
		}
		statuses, err := workspaceGatewayStatusesFor(r.Context(), deps.Store, user.UID, slugs, nowFn())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "workspace_status_failed")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"workspaces": statuses})
	})

	ticketHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		gatewayID := r.PathValue("gatewayId")
		if !validGatewayIDRe.MatchString(gatewayID) {
			server.WriteError(w, http.StatusNotFound, "not-found")
			return
		}
		root, err := deps.Store.GetGatewayRoot(r.Context(), gatewayID)
		if err != nil || root == nil {
			server.WriteError(w, http.StatusNotFound, "not-found")
			return
		}
		wsSlug := strings.TrimSpace(r.URL.Query().Get("workspaceSlug"))
		if wsSlug == "" && ResolveGatewayClass(root) != "shared" && root.BuilderSlug != nil {
			wsSlug = *root.BuilderSlug
		}
		if wsSlug == "" {
			server.WriteError(w, http.StatusNotFound, "not-found")
			return
		}
		scope, err := WorkspaceScopeFor(r.Context(), deps.Store, root, wsSlug, true)
		if err != nil || scope == nil {
			server.WriteError(w, http.StatusNotFound, "not-found")
			return
		}
		var sizingKey string
		if deps.ReadSizingKey != nil && scope.OwnerUID != user.UID && PerUserControlIdentity(root) {
			sizingKey, _ = deps.ReadSizingKey(r.Context(), scope.OwnerUID)
		}
		access, err := ResolvePrincipalAccess(r.Context(), deps.Store, *scope, user.UID, sizingKey)
		if err != nil || access.Kind == "denied" || !access.Dashboard {
			uidCopy := user.UID
			_ = deps.Store.RecordAccessDenial(r.Context(), nowFn().UnixMilli(), gatewayID, &uidCopy, access.Reason, map[string]any{
				"workspaceSlug": scope.WorkspaceSlug,
				"ownerUid":      scope.OwnerUID,
				"actorUid":      user.UID,
				"source":        "system",
			})
			server.WriteError(w, http.StatusNotFound, "not-found")
			return
		}
		if !ControlUIAccessEnabled(root) {
			server.WriteError(w, http.StatusForbidden, "capability-disabled")
			return
		}
		if deps.FeaturePolicy != nil {
			profile := ""
			if root.Profile != nil {
				profile = *root.Profile
			}
			decision := deps.FeaturePolicy.Evaluate(r.Context(), FlagOpenClawDashboard, FeatureSubject{
				UID:            user.UID,
				IsAdmin:        user.IsAdmin,
				WorkspaceSlug:  scope.WorkspaceSlug,
				GatewayClass:   ResolveGatewayClass(root),
				GatewayProfile: profile,
			}, "openclaw-dashboard")
			if decision.State == "disabled" {
				server.WriteError(w, http.StatusNotFound, "feature_unavailable")
				return
			}
			if decision.State == "unavailable" {
				server.WriteError(w, http.StatusServiceUnavailable, "feature_evaluation_unavailable")
				return
			}
		}
		if apiOrigin == "" {
			server.WriteError(w, http.StatusServiceUnavailable, "api_public_url_missing")
			return
		}
		grant, err := issueLaunch(r.Context(), deps.Store, *scope, user.UID, sizingKey, nowFn())
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "ticket_mint_failed")
			return
		}
		switch grant.refusal {
		case "not-found":
			server.WriteError(w, 404, grant.refusal)
			return
		case "capability-disabled":
			server.WriteError(w, 403, grant.refusal)
			return
		case "not-ready":
			server.WriteJSON(w, 409, map[string]any{"error": "gateway-not-ready", "retryable": true})
			return
		}
		server.WriteJSON(w, http.StatusCreated, map[string]any{
			"launchUrl": apiOrigin + "/g/" + gatewayID + "/openclaw/launch/" + grant.ticket,
			"expiresAt": grant.expiresAt,
		})
	})

	wrap := func(lim *middleware.RateLimiter, scope string, h http.Handler) http.Handler {
		if lim != nil {
			h = lim.Middleware(scope, h)
		}
		return middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, h))
	}

	mux.Handle("GET /gateways/me", wrap(deps.ListLimiter, "user", meHandler))
	mux.Handle("GET /workspaces/gateway-status", wrap(deps.ListLimiter, "user", statusHandler))
	ticketLimiter := middleware.NewRateLimiter(6, time.Minute, map[string]any{"error": "ticket-rate-limited", "retryable": true}, nil)
	mux.Handle("POST /gateways/{gatewayId}/openclaw-ticket", wrap(ticketLimiter, "user-gateway", ticketHandler))
	return mux
}

func listIsolatedGatewaysForUser(ctx context.Context, deps UserGatewaysDeps, uid string) ([]map[string]any, error) {
	u, err := deps.Store.GetUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	owned, err := deps.Store.ListGatewayRootsByOwner(ctx, uid)
	if err != nil {
		return nil, err
	}
	memberships, err := deps.Store.ListWorkspaceMembersForUID(ctx, uid)
	if err != nil {
		return nil, err
	}

	type candidate struct {
		root          platformstate.GatewayRoot
		workspaceSlug string
	}
	var candidates []candidate
	for _, r := range owned {
		slug := ""
		if r.BuilderSlug != nil {
			slug = *r.BuilderSlug
		}
		candidates = append(candidates, candidate{root: r, workspaceSlug: slug})
	}
	if u != nil && u.Gateway != nil && u.Gateway.GatewayID != "" && u.Slug != nil && *u.Slug != "" {
		if r, gerr := deps.Store.GetGatewayRoot(ctx, u.Gateway.GatewayID); gerr == nil && r != nil {
			candidates = append(candidates, candidate{root: *r, workspaceSlug: *u.Slug})
		}
	}
	for _, m := range memberships {
		if !IsCanonicalWorkspaceMembership(&m) {
			continue
		}
		ws, werr := deps.Store.GetWorkspace(ctx, m.WorkspaceSlug)
		if werr != nil || ws == nil {
			continue
		}
		owner, oerr := deps.Store.GetUser(ctx, ws.OwnerUID)
		if oerr != nil || owner == nil || owner.Gateway == nil || !UserAssignedTo(owner, owner.Gateway.GatewayID, m.WorkspaceSlug) {
			continue
		}
		if r, gerr := deps.Store.GetGatewayRoot(ctx, owner.Gateway.GatewayID); gerr == nil && r != nil {
			candidates = append(candidates, candidate{root: *r, workspaceSlug: m.WorkspaceSlug})
		}
	}

	seen := make(map[string]struct{})
	entries := make([]map[string]any, 0)
	for _, cand := range candidates {
		scope, err := WorkspaceScopeFor(ctx, deps.Store, &cand.root, cand.workspaceSlug, false)
		if err != nil || scope == nil {
			continue
		}
		key := scope.GatewayID + "\x00" + scope.WorkspaceSlug
		if _, dup := seen[key]; dup {
			continue
		}
		var sizingKey string
		if deps.ReadSizingKey != nil && scope.OwnerUID != uid && PerUserControlIdentity(&cand.root) {
			sizingKey, _ = deps.ReadSizingKey(ctx, scope.OwnerUID)
		}
		access, err := ResolvePrincipalAccess(ctx, deps.Store, *scope, uid, sizingKey)
		if err != nil || access.Kind == "denied" {
			continue
		}
		seen[key] = struct{}{}

		owner, _ := deps.Store.GetUser(ctx, scope.OwnerUID)
		isCurrent := UserAssignedTo(owner, cand.root.GatewayID, scope.WorkspaceSlug)
		gwClass := ResolveGatewayClass(&cand.root)
		profile := "standard"
		if cand.root.Profile != nil && *cand.root.Profile != "" {
			profile = *cand.root.Profile
		}
		imgProfile := cand.root.ImageProfile
		if imgProfile == "" {
			imgProfile = gwClass
		}
		ctrlEnabled := access.Dashboard && ControlUIAccessEnabled(&cand.root)
		ctrlReady := ctrlEnabled && isCurrent && controlUIReady(ctx, deps.Store, &cand.root)

		var imageTag string
		if cand.root.LiveRelease != nil {
			if rel, rerr := deps.Store.GetGatewayRelease(ctx, cand.root.GatewayID, *cand.root.LiveRelease); rerr == nil && rel != nil {
				imageTag, _ = rel.Payload["imageTag"].(string)
			}
		}
		reg, _ := deps.Store.GetFleetRegistry(ctx, cand.root.GatewayID)
		hasDesktop := reg != nil && reg.Runtime != nil && *reg.Runtime == "gce-vm"

		entry := map[string]any{
			"gatewayId":           cand.root.GatewayID,
			"workspaceSlug":       scope.WorkspaceSlug,
			"profile":             profile,
			"gatewayClass":        gwClass,
			"imageProfile":        imgProfile,
			"desiredStatus":       cand.root.DesiredStatus,
			"controlUiEnabled":    ctrlEnabled,
			"controlUiReady":      ctrlReady,
			"hasDesktop":          hasDesktop,
			"isCurrentAssignment": isCurrent,
			"via":                 access.Kind,
			"capabilities": map[string]any{
				"dashboard":           access.Dashboard,
				"workspaceManagement": access.WorkspaceManagement,
			},
		}
		if status := gatewayConfigStatus(reg, cand.root.GatewayID); status != nil {
			entry["configStatus"] = status
		}
		if imageTag != "" {
			entry["imageTag"] = imageTag
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		gi, _ := entries[i]["gatewayId"].(string)
		gj, _ := entries[j]["gatewayId"].(string)
		if gi != gj {
			return gi < gj
		}
		wi, _ := entries[i]["workspaceSlug"].(string)
		wj, _ := entries[j]["workspaceSlug"].(string)
		return wi < wj
	})
	return entries, nil
}

func parseRequestedWorkspaceSlugs(raw string, has bool) ([]string, string) {
	if !has {
		return nil, ""
	}
	seen := make(map[string]struct{})
	var slugs []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; !dup {
			seen[trimmed] = struct{}{}
			slugs = append(slugs, trimmed)
		}
	}
	if len(slugs) > maxWorkspaceStatusSlugs {
		return nil, "too-many-workspaces"
	}
	for _, s := range slugs {
		if !usernameSlugRe.MatchString(s) {
			return nil, "invalid-workspace-slug"
		}
	}
	return slugs, ""
}

func workspaceGatewayStatusesFor(ctx context.Context, store UserGatewaysStore, uid string, slugs []string, now time.Time) ([]map[string]any, error) {
	if len(slugs) == 0 {
		return []map[string]any{}, nil
	}
	wsMemberships, err := store.ListWorkspaceMembersForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	projSlugs, err := store.ListProjectMembersForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	memberOf := make(map[string]struct{})
	for _, m := range wsMemberships {
		if IsCanonicalWorkspaceMembership(&m) {
			memberOf[m.WorkspaceSlug] = struct{}{}
		}
	}
	for _, s := range projSlugs {
		memberOf[s] = struct{}{}
	}
	out := make([]map[string]any, 0, len(slugs))
	for _, slug := range slugs {
		ws, err := store.GetWorkspace(ctx, slug)
		if err != nil {
			return nil, err
		}
		if ws == nil || ws.OwnerUID == "" {
			continue
		}
		if _, isMem := memberOf[slug]; ws.OwnerUID != uid && !isMem {
			continue
		}
		owner, err := store.GetUser(ctx, ws.OwnerUID)
		if err != nil {
			return nil, err
		}
		var gwID *string
		var gwClass *string
		runtimeStatus := "unknown"
		if owner != nil && owner.Gateway != nil && owner.Gateway.GatewayID != "" && owner.Slug != nil && *owner.Slug == slug {
			id := owner.Gateway.GatewayID
			gwID = &id
			root, err := store.GetGatewayRoot(ctx, id)
			if err != nil {
				return nil, err
			}
			if root != nil && root.GatewayID == id {
				cls := ResolveGatewayClass(root)
				gwClass = &cls
				reg, err := store.GetFleetRegistry(ctx, id)
				if err != nil {
					return nil, err
				}
				runtimeStatus = workspaceRuntimeStatus(reg, id, now.UnixMilli())
			}
		}
		var activation any
		if owner != nil {
			lease := owner.ActivationLease
			switch status, _ := lease["status"].(string); status {
			case "requested", "provisioning", "activating", "active", "returning":
				var target any
				if id, _ := lease["targetGatewayId"].(string); id != "" {
					target = id
				}
				activation = map[string]any{"status": status, "targetGatewayId": target}
			}
		}
		out = append(out, map[string]any{
			"workspaceSlug": slug,
			"gatewayId":     gwID,
			"gatewayClass":  gwClass,
			"runtimeStatus": runtimeStatus,
			"activation":    activation,
		})
	}
	return out, nil
}

func workspaceRuntimeStatus(reg *platformstate.FleetRegistryRecord, id string, now int64) string {
	if reg == nil || reg.GatewayID != id {
		return "unknown"
	}
	switch reg.Lifecycle {
	case "provisioning":
		return "booting"
	case "failed":
		return "error"
	}
	status, _ := reg.Heartbeat["status"].(string)
	switch status {
	case "ready", "booting":
		at := controlMillis(reg.Heartbeat["lastHeartbeatAt"])
		if at <= 0 || at > now+5000 || now-at > 180000 {
			return "unreachable"
		}
		// Mirror the Fleet wake gate on the workspace badge. A running
		// supervisor alone does not establish current-boot chat readiness.
		if status == "ready" && reg.Runtime != nil && *reg.Runtime == "gce-vm" && reg.WakeAssignment != "" && reg.WakeReceiptCurrent() {
			boot := controlMillis(reg.VM["startedAt"])
			if !reg.WakeOwnerMatches() || reg.VM["status"] != "RUNNING" || boot <= 0 || at < boot {
				return "booting"
			}
			if raw := reg.Heartbeat["coachReadyForBoot"]; raw != nil && controlMillis(raw) != boot {
				return "booting"
			}
		}
		return status
	case "unreachable", "error":
		return status
	default:
		return "unknown"
	}
}

func gatewayConfigStatus(reg *platformstate.FleetRegistryRecord, gatewayID string) map[string]string {
	if reg == nil || reg.GatewayID != gatewayID || reg.Lifecycle != "serving" {
		return nil
	}
	cfg, _ := reg.Heartbeat["configStatus"].(map[string]any)
	state, _ := cfg["state"].(string)
	switch state {
	case "clean", "dirty", "syncing", "error", "unavailable":
	default:
		return nil
	}
	status := map[string]string{"state": state}
	for field, limit := range map[string]int{"acceptedCommit": 128, "lastSyncedAt": 64, "lastErrorCode": 80} {
		if value, ok := cfg[field].(string); ok && value != "" && jstext.Length(value) <= limit {
			status[field] = value
		}
	}
	return status
}
