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
	if pid == "" {
		return true
	}
	if !strings.HasSuffix(r.URL.Path, "/broker-inspect") {
		return false
	}
	p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
	return err == nil && p != nil && p.OwnerUID == uid && p.OwnerActive != nil && *p.OwnerActive && slices.Contains([]string{"idea", "building", "launched", "paused"}, val(p.Status)) && val(p.ProvisioningState) == "active" && (p.CommercialLifecycleStatus == nil || *p.CommercialLifecycleStatus == "active")
}

func (d OpenClawRuntimeDeps) VerifyOwnerAutomation(ctx context.Context, agent, uid string, u *platformstate.PlatformUserRecord, input any) (string, string, bool) {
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

type AgentChat struct {
	Runtime      OpenClawRuntimeDeps
	Host         *hosts.MattermostChatHost
	RenderAvatar func([]byte) ([]byte, error)
	Limiter      *middleware.RateLimiter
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
	d := h.Runtime
	ctx := r.Context()
	u, err := d.agentOwner(ctx, b.GatewayID, slug)
	if err != nil || u == nil || b.OwnerUID != "" && b.OwnerUID != u.UID || body["gatewayId"] != nil && body["gatewayId"] != b.GatewayID || u.OpenClaw.AgentID != agent && !slices.Contains(u.Agents.AgentIDs, agent) || !d.ownerWorkspace(ctx, u, agent) {
		server.WriteError(w, 403, "forbidden")
		return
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
	bot, err := d.Store.GetUserSecret(ctx, u.UID, platformstate.DefaultAgentMattermostSecretID)
	if err != nil || bot == nil || bot.Kind == "connector" || bot.PersonalToken == "" || !mmPostIDRe.MatchString(val(bot.MattermostUserID)) {
		server.WriteError(w, 403, "no-coach-identity")
		return
	}
	c := toolChat{d: d, owner: u, slug: slug, site: strings.TrimSuffix(site.String(), "/"), token: human.PersonalToken, unread: bot.PersonalToken, bot: *bot.MattermostUserID, channels: map[string]record{}}
	c.execute(w, r, body)
}
func (h AgentChat) syncIdentity(ctx context.Context, w http.ResponseWriter, uid string, body record) {
	updated := []string{}
	name := strings.TrimSpace(stringValue(body["name"]))
	if len([]rune(name)) > 80 {
		server.WriteError(w, 400, "invalid_name")
		return
	}
	if name != "" {
		updated = append(updated, "name")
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
		updated = append(updated, "persona")
	}
	if v, ok := body["emoji"]; ok {
		emoji := stringValue(v)
		if strings.TrimSpace(emoji) == "" || len([]rune(emoji)) > 32 {
			server.WriteError(w, 400, "invalid_emoji")
			return
		}
		updated = append(updated, "emoji")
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
