package brokers

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (d OpenClawRuntimeDeps) ownerWorkspace(ctx context.Context, u *platformstate.PlatformUserRecord, agent string) bool {
	if u == nil || val(u.Slug) == "" || val(u.WorkspaceID) != val(u.Slug) || agent != "octogee-"+val(u.Slug)+"-coach" {
		return false
	}
	ws, err := d.Store.GetWorkspace(ctx, val(u.Slug))
	return err == nil && ws != nil && ws.OwnerUID == u.UID && ws.OwnerActive != nil && *ws.OwnerActive
}
func (d OpenClawRuntimeDeps) VerifyAgentOwner(ctx context.Context, r *http.Request, gw, agent, uid string, u *platformstate.PlatformUserRecord) bool {
	if u == nil || u.UID != uid {
		return false
	}
	slug, pid, ok := slugFromAgentID(agent)
	if !ok || slug != val(u.Slug) || !d.ownerWorkspace(ctx, u, "octogee-"+slug+"-coach") {
		return false
	}
	inspection := r.Method == http.MethodPost && r.URL.Path == "/broker-inspect"
	if HasTurnToken(r, nil) || (!inspection && d.TurnVerifier.Enforce()) {
		claims, err := d.TurnVerifier.VerifyRequest(r, nil, gw)
		if err != nil {
			return false
		}
		if claims.WorkspaceID != slug || claims.AgentID == "" || claims.AgentID != agent || !claims.IsOwner || claims.ActorUID != uid || claims.TaintClass != turncap.TaintTrustedOwner {
			return false
		}
	}
	if pid == "" {
		return true
	}
	if !inspection {
		return false
	}
	p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	return err == nil && p != nil && p.OwnerUID == uid && p.OwnerActive != nil && *p.OwnerActive && slices.Contains([]string{"idea", "building", "launched", "paused"}, val(p.Status)) && val(p.ProvisioningState) == "active" && (p.CommercialLifecycleStatus == nil || *p.CommercialLifecycleStatus == "active")
}

func (d OpenClawRuntimeDeps) verifyLegacyOwnerAutomation(ctx context.Context, agent, uid string, u *platformstate.PlatformUserRecord, input any) (string, string, bool) {
	rc, _ := input.(record)
	if len(rc) != 5 || u == nil || u.UID != uid || !d.ownerWorkspace(ctx, u, agent) {
		return "", "", false
	}
	mm, slug := val(u.MattermostUserID), val(u.Slug)
	ch := stringValue(rc["nativeChannelId"])
	if !mmPostIDRe.MatchString(mm) || !mmPostIDRe.MatchString(ch) || rc["channel"] != "mattermost" || rc["accountId"] != agentAccount(slug, "") || rc["requesterSenderId"] != mm || rc["to"] != "user:"+mm && rc["to"] != "channel:"+ch {
		return "", "", false
	}
	row, err := d.Store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
	if err != nil || row == nil || row.ArchivedAt != nil || val(row.MattermostChannelID) != ch {
		return "", "", false
	}
	return mm, ch, true
}

func (d OpenClawRuntimeDeps) VerifyOwnerAutomation(ctx context.Context, r *http.Request, gw, agent, uid string, u *platformstate.PlatformUserRecord, body map[string]any) (string, string, bool) {
	if u == nil || u.UID != uid || !d.ownerWorkspace(ctx, u, agent) {
		return "", "", false
	}
	if d.TurnVerifier.AllowLegacyFallback(r, body) {
		var reqCtx any
		if body != nil {
			reqCtx = body["requestContext"]
		}
		return d.verifyLegacyOwnerAutomation(ctx, agent, uid, u, reqCtx)
	}
	claims, err := d.TurnVerifier.VerifyRequest(r, body, gw)
	if err != nil {
		return "", "", false
	}
	mm, slug := val(u.MattermostUserID), val(u.Slug)
	if !mmPostIDRe.MatchString(mm) || !mmPostIDRe.MatchString(claims.ChannelID) {
		return "", "", false
	}
	if claims.WorkspaceID != slug || claims.AgentID == "" || claims.AgentID != agent || !claims.IsOwner || claims.ActorUID != uid || claims.TaintClass != turncap.TaintTrustedOwner {
		return "", "", false
	}
	if claims.ActorMattermostUserID != "" && claims.ActorMattermostUserID != mm {
		return "", "", false
	}
	row, err := d.Store.GetWorkspaceChannel(ctx, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
	if err != nil || row == nil || row.ArchivedAt != nil || val(row.MattermostChannelID) != claims.ChannelID {
		return "", "", false
	}
	return mm, claims.ChannelID, true
}

type AgentChat struct {
	Runtime      OpenClawRuntimeDeps
	TurnVerifier *TurnVerifier
	Host         *hosts.MattermostChatHost
	Product      *HTTPProductModelAccess
	RenderAvatar func([]byte) ([]byte, error)
	Limiter      *middleware.RateLimiter
}

type agentChatRequestContext struct {
	present           bool
	requesterSenderID string
	nativeChannelID   string
	accountID         string
}

func parseAgentChatRequestContext(body record, slug, pid string) (agentChatRequestContext, int) {
	raw, exists := body["requestContext"]
	if !exists {
		return agentChatRequestContext{}, 0
	}
	rc, ok := raw.(map[string]any)
	if !ok || rc == nil {
		return agentChatRequestContext{}, http.StatusForbidden
	}
	rawSender, hasSender := rc["requesterSenderId"]
	senderStr, senderOK := rawSender.(string)
	reqSender := strings.TrimSpace(senderStr)
	if !hasSender || !senderOK || !mmPostIDRe.MatchString(reqSender) {
		return agentChatRequestContext{}, http.StatusForbidden
	}
	var nativeCh string
	if rawCh, hasCh := rc["nativeChannelId"]; hasCh && rawCh != nil {
		chStr, chOK := rawCh.(string)
		if !chOK {
			return agentChatRequestContext{}, http.StatusForbidden
		}
		nativeCh = strings.TrimSpace(chStr)
		if nativeCh != "" && !mmPostIDRe.MatchString(nativeCh) {
			return agentChatRequestContext{}, http.StatusForbidden
		}
	}
	var accID string
	if rawAcc, hasAcc := rc["accountId"]; hasAcc && rawAcc != nil {
		accStr, accOK := rawAcc.(string)
		if !accOK {
			return agentChatRequestContext{}, http.StatusForbidden
		}
		accID = strings.TrimSpace(accStr)
		if accID != "" && accID != agentAccount(slug, pid) {
			return agentChatRequestContext{}, http.StatusForbidden
		}
	}
	return agentChatRequestContext{
		present:           true,
		requesterSenderID: reqSender,
		nativeChannelID:   nativeCh,
		accountID:         accID,
	}, 0
}

func (h AgentChat) effectiveTurnVerifier() *TurnVerifier {
	if h.TurnVerifier != nil {
		return h.TurnVerifier
	}
	return h.Runtime.TurnVerifier
}

func (h AgentChat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	b, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || b.Kind != "gateway" || b.GatewayID == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	slug := stringValue(body["workspaceSlug"])
	if !platformstate.ValidUsername(slug) {
		server.WriteError(w, 400, "invalid_workspace_slug")
		return
	}
	agent := stringValue(body["agentId"])
	agentSlug, pid, agentOK := slugFromAgentID(agent)
	if !agentOK || agentSlug != slug {
		server.WriteError(w, 403, "forbidden")
		return
	}
	d := h.Runtime
	ctx := r.Context()
	u, err := d.agentOwnerForBound(ctx, b, slug)
	if err != nil || u == nil || b.OwnerUID != "" && b.OwnerUID != u.UID || body["gatewayId"] != nil && body["gatewayId"] != b.GatewayID || u.OpenClaw.AgentID != agent && !slices.Contains(u.Agents.AgentIDs, agent) || !d.ownerWorkspace(ctx, u, "octogee-"+slug+"-coach") {
		server.WriteError(w, 403, "forbidden")
		return
	}

	ownerMM := val(u.MattermostUserID)
	var isNonOwner bool
	var requester *platformstate.PlatformUserRecord
	var requesterMMID string
	var checkMMChannelID string

	tv := h.effectiveTurnVerifier()
	if tv.AllowLegacyFallback(r, body) {
		reqCtx, status := parseAgentChatRequestContext(body, slug, pid)
		if status == http.StatusBadRequest {
			server.WriteError(w, 400, "invalid_request")
			return
		}
		if status != 0 {
			server.WriteError(w, 403, "forbidden")
			return
		}

		// Shared gateways (b.OwnerUID == "") and project-scoped agents (pid != "")
		// must always supply attested requestContext; dedicated gateways (b.OwnerUID != "")
		// without requestContext remain allowed during staged rollout.
		if b.OwnerUID == "" && (!reqCtx.present || reqCtx.requesterSenderID == "") {
			server.WriteError(w, 403, "forbidden")
			return
		}
		if pid != "" {
			if r.URL.Path == "/agent/set-coach-identity" || !reqCtx.present || reqCtx.requesterSenderID == "" || reqCtx.nativeChannelID == "" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			p, perr := d.Store.GetWorkspaceProject(ctx, slug, pid)
			if perr != nil || p == nil || p.OwnerUID != u.UID || p.OwnerActive == nil || !*p.OwnerActive || p.ArchivedAt != nil || val(p.CommercialLifecycleStatus) == "archived" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			originLane, lerr := d.lane(ctx, reqCtx.nativeChannelID)
			if lerr != nil || originLane == nil || originLane.slug != slug || originLane.pid != pid || !originLane.usable() {
				server.WriteError(w, 403, "forbidden")
				return
			}
		}

		isNonOwner = reqCtx.requesterSenderID != "" && reqCtx.requesterSenderID != ownerMM
		requesterMMID = reqCtx.requesterSenderID
		checkMMChannelID = reqCtx.nativeChannelID
		if isNonOwner {
			// Shared gateways do not host collaborative non-owner sessions; set-coach-identity is owner-only everywhere.
			if b.OwnerUID == "" || r.URL.Path == "/agent/set-coach-identity" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			requester, err = d.Store.FindUserByMattermostUserID(ctx, reqCtx.requesterSenderID)
			if err != nil || !userAllowsInteractive(requester) {
				server.WriteError(w, 403, "forbidden")
				return
			}
			if reqCtx.nativeChannelID != "" {
				originLane, lerr := d.lane(ctx, reqCtx.nativeChannelID)
				if lerr != nil || originLane == nil || originLane.slug != slug || (originLane.pid == "" && originLane.channel.ChannelID == "coach-dm") || val(originLane.channel.Kind) == "coach-dm" {
					server.WriteError(w, 403, "forbidden")
					return
				}
				role, rerr := d.role(ctx, originLane, requester.UID, reqCtx.requesterSenderID)
				if rerr != nil || role == "" {
					server.WriteError(w, 403, "forbidden")
					return
				}
			}
		}
	} else {
		claims, err := tv.VerifyRequest(r, body, b.GatewayID)
		if err != nil {
			server.WriteError(w, 403, "forbidden")
			return
		}
		if claims.WorkspaceID != slug || claims.AgentID == "" || claims.AgentID != agent {
			server.WriteError(w, 403, "forbidden")
			return
		}

		// Shared gateways (b.OwnerUID == "") host owner-only sessions; never allow non-owner or mismatched actors.
		if b.OwnerUID == "" && (!claims.IsOwner || claims.ActorUID != u.UID) {
			server.WriteError(w, 403, "forbidden")
			return
		}
		if r.URL.Path == "/agent/set-coach-identity" {
			if pid != "" || !claims.IsOwner || claims.ActorUID != u.UID || claims.TaintClass != turncap.TaintTrustedOwner {
				server.WriteError(w, 403, "forbidden")
				return
			}
		}
		if pid != "" {
			p, perr := d.Store.GetWorkspaceProject(ctx, slug, pid)
			if perr != nil || p == nil || p.OwnerUID != u.UID || p.OwnerActive == nil || !*p.OwnerActive || p.ArchivedAt != nil || val(p.CommercialLifecycleStatus) == "archived" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			originLane, lerr := d.lane(ctx, claims.ChannelID)
			if lerr != nil || originLane == nil || originLane.slug != slug || originLane.pid != pid || !originLane.usable() {
				server.WriteError(w, 403, "forbidden")
				return
			}
		}

		isNonOwner = !claims.IsOwner
		checkMMChannelID = claims.ChannelID
		if claims.IsOwner {
			if claims.ActorUID != u.UID {
				server.WriteError(w, 403, "forbidden")
				return
			}
			if claims.ActorMattermostUserID != "" && ownerMM != "" && claims.ActorMattermostUserID != ownerMM {
				server.WriteError(w, 403, "forbidden")
				return
			}
			requesterMMID = ownerMM
		} else {
			// Shared gateways do not host collaborative non-owner sessions; set-coach-identity is owner-only everywhere.
			if b.OwnerUID == "" || r.URL.Path == "/agent/set-coach-identity" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			requester, err = d.Store.GetUser(ctx, claims.ActorUID)
			if err != nil || !userAllowsInteractive(requester) {
				server.WriteError(w, 403, "forbidden")
				return
			}
			requesterMMID = val(requester.MattermostUserID)
			if !mmPostIDRe.MatchString(requesterMMID) || (claims.ActorMattermostUserID != "" && claims.ActorMattermostUserID != requesterMMID) {
				server.WriteError(w, 403, "forbidden")
				return
			}
			originLane, lerr := d.lane(ctx, claims.ChannelID)
			if lerr != nil || originLane == nil || originLane.slug != slug || (originLane.pid == "" && originLane.channel.ChannelID == "coach-dm") || val(originLane.channel.Kind) == "coach-dm" {
				server.WriteError(w, 403, "forbidden")
				return
			}
			role, rerr := d.role(ctx, originLane, requester.UID, requesterMMID)
			if rerr != nil || role == "" {
				server.WriteError(w, 403, "forbidden")
				return
			}
		}
	}

	if r.URL.Path == "/agent/set-coach-identity" {
		if h.Limiter != nil {
			if allowed, _, _, _ := h.Limiter.Allow(b.GatewayID + ":" + u.UID); !allowed {
				server.WriteError(w, 429, "rate_limited")
				return
			}
		}
		h.syncIdentity(ctx, w, u.UID, body)
		return
	}
	site, err := url.Parse(stringValue(body["siteUrl"]))
	if err != nil || site.User != nil || site.Host == "" || site.Scheme != "https" && site.Scheme != "http" {
		server.WriteError(w, 400, "invalid_site_url")
		return
	}
	human, err := d.Store.GetUserSecret(ctx, u.UID, platformstate.UserMattermostSecretID)
	if err != nil || human == nil || human.PersonalToken == "" || human.Kind == "connector" {
		server.WriteError(w, 403, "no-builder-pat")
		return
	}
	botSecretID := platformstate.DefaultAgentMattermostSecretID
	if pid != "" {
		botSecretID = platformstate.ProjectAgentSecretPrefix + pid
	}
	bot, err := d.Store.GetUserSecret(ctx, u.UID, botSecretID)
	if err != nil || bot == nil || bot.Kind == "connector" || bot.PersonalToken == "" || !mmPostIDRe.MatchString(val(bot.MattermostUserID)) {
		server.WriteError(w, 403, "no-coach-identity")
		return
	}
	if isNonOwner && checkMMChannelID != "" {
		if d.mmMember(ctx, human.PersonalToken, checkMMChannelID, requesterMMID) != nil {
			server.WriteError(w, 403, "forbidden")
			return
		}
	}
	c := toolChat{
		d:             d,
		owner:         u,
		requester:     requester,
		requesterMMID: requesterMMID,
		nonOwner:      isNonOwner,
		projectSlug:   pid,
		slug:          slug,
		site:          strings.TrimSuffix(site.String(), "/"),
		token:         human.PersonalToken,
		unread:        bot.PersonalToken,
		bot:           *bot.MattermostUserID,
		channels:      map[string]record{},
	}
	c.execute(w, r, body)
}
func (h AgentChat) syncIdentity(ctx context.Context, w http.ResponseWriter, uid string, body record) {
	updated, text := []string{}, map[string]any{}
	name := strings.TrimSpace(stringValue(body["name"]))
	if len([]rune(name)) > 80 {
		server.WriteError(w, 400, "invalid_name")
		return
	}
	if name != "" {
		updated, text["name"] = append(updated, "name"), name
	}
	vibe, ok := body["vibe"].(string)
	if !ok {
		vibe, ok = body["persona"].(string)
	}
	if ok {
		if len([]rune(vibe)) > 2000 {
			server.WriteError(w, 400, "invalid_persona")
			return
		}
		updated, text["persona"] = append(updated, "persona"), vibe
	}
	if v, ok := body["emoji"]; ok {
		emoji := strings.TrimSpace(stringValue(v))
		if emoji == "" || len([]rune(emoji)) > 32 {
			server.WriteError(w, 400, "invalid_emoji")
			return
		}
		updated, text["emoji"] = append(updated, "emoji"), emoji
	}
	var avatar []byte
	if raw := stringValue(body["avatarBase64"]); raw != "" {
		img, err := base64.StdEncoding.DecodeString(raw)
		if err != nil || h.RenderAvatar == nil {
			server.WriteError(w, 400, "invalid_avatar")
			return
		}
		avatar, err = h.RenderAvatar(img)
		if err != nil {
			server.WriteError(w, 400, "invalid_avatar")
			return
		}
	}
	if len(updated) == 0 && avatar == nil {
		server.WriteError(w, 400, "empty_identity")
		return
	}
	if h.Runtime.DB == nil {
		server.WriteError(w, 503, "identity_unavailable")
		return
	}
	repo := h.Runtime.DB.Workspaces
	record, err := repo.GetAgentIdentity(ctx, uid)
	if err != nil {
		server.WriteError(w, 503, "identity_unavailable")
		return
	}
	if len(text) > 0 && (h.Product == nil || h.Product.saveIdentity(ctx, uid, "sync", text) != nil) {
		server.WriteError(w, 503, "identity_unavailable")
		return
	}
	id := stringValue(record["mattermostUserId"])
	if err := repo.PutAgentIdentity(ctx, uid, id, time.Now().UnixMilli()); err != nil {
		server.WriteError(w, 503, "identity_unavailable")
		return
	}
	if id != "" && (name != "" || avatar != nil) {
		if h.Host == nil || name != "" && h.Host.RenameBot(ctx, id, name) != nil || avatar != nil && h.Host.UploadAvatar(ctx, id, avatar) != nil {
			server.WriteError(w, 502, "identity_sync_failed")
			return
		}
		if avatar != nil {
			updated = append(updated, "avatar")
		}
	}
	server.WriteJSON(w, 200, map[string]any{"updated": updated})
}
