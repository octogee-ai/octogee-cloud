package brokers

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const candidateLimit = 512

var errDirectory = errors.New("channel directory unavailable")

// Candidates are workspace scoped. Mattermost access is verified separately
// for each requested channel, including a fresh check of the viewer identity.
func (d OpenClawRuntimeDeps) controlCandidates(ctx context.Context, slug string) ([]record, error) {
	if !platformstate.ValidUsername(slug) {
		return nil, errDirectory
	}
	projects, err := d.DB.Workspaces.ListProjects(ctx, slug)
	if err != nil {
		return nil, err
	}
	if len(projects) > candidateLimit {
		return nil, errDirectory
	}
	scopes := []platformstate.WorkspaceChannelScope{{WorkspaceSlug: slug}}
	for _, p := range projects {
		if val(p.CommercialLifecycleStatus) != "archived" {
			scopes = append(scopes, platformstate.WorkspaceChannelScope{WorkspaceSlug: slug, ProjectSlug: &p.ProjectSlug})
		}
	}
	ids := make([]string, 0)
	seen := map[string]bool{}
	for _, scope := range scopes {
		channels, err := d.Store.ListWorkspaceChannels(ctx, scope)
		if err != nil {
			return nil, err
		}
		if len(channels)+len(ids) > candidateLimit {
			return nil, errDirectory
		}
		for i := range channels {
			ch := &channels[i]
			if ch.ArchivedAt != nil || scope.ProjectSlug == nil && (ch.ChannelID == "admin" || ch.ChannelID == "coach-dm") {
				continue
			}
			lane := chatLane{channel: ch, pid: val(scope.ProjectSlug)}
			id := val(ch.MattermostChannelID)
			if !lane.usable() || !mmPostIDRe.MatchString(id) || seen[id] {
				return nil, errDirectory
			}
			ids = append(ids, id)
			seen[id] = true
		}
	}
	sort.Strings(ids)
	out := make([]record, 0, len(ids))
	for _, id := range ids {
		out = append(out, record{"channelId": id})
	}
	return out, nil
}

type channelGrant struct {
	target                 record
	caller, token, gateway string
}

func (d OpenClawRuntimeDeps) channelAccess(ctx context.Context, uid, id, workspace string, active bool) (*channelGrant, error) {
	l, err := d.lane(ctx, id)
	if err == errMissing || err == errBinding {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if workspace != "" && workspace != l.slug || active && !l.usable() {
		return nil, nil
	}
	owner, err := d.Store.GetUser(ctx, l.workspace.OwnerUID)
	if err != nil || owner == nil || val(owner.Slug) != l.slug || owner.Gateway == nil {
		return nil, err
	}
	caller := owner
	if uid != owner.UID {
		caller, err = d.Store.GetUser(ctx, uid)
		if err != nil {
			return nil, err
		}
	}
	if caller == nil || !mmPostIDRe.MatchString(val(caller.MattermostUserID)) {
		return nil, nil
	}
	sec, err := d.Store.GetUserSecret(ctx, uid, platformstate.UserMattermostSecretID)
	if err != nil || sec == nil || sec.PersonalToken == "" {
		return nil, err
	}
	project := ""
	if l.project != nil && l.project.Agent != nil {
		project = l.pid
	}
	agent, err := d.agentIdentity(ctx, owner, project)
	if project != "" && err == errMissing {
		agent, err = d.agentIdentity(ctx, owner, "")
	}
	if err == errMissing {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var me record
	if err = d.mmRead(ctx, sec.PersonalToken, "users/me", &me); err != nil {
		return nil, err
	}
	mmID := *caller.MattermostUserID
	if me["id"] != mmID {
		return nil, errBinding
	}
	if err = d.mmMember(ctx, sec.PersonalToken, id, mmID); err != nil {
		return nil, err
	}
	target := record{"ownerUid": owner.UID, "workspaceSlug": l.slug, "agentId": agent["agentId"], "agentMmUserId": agent["coachMmUserId"]}
	if l.pid != "" {
		target["projectId"] = l.pid
	}
	return &channelGrant{target: target, caller: mmID, token: sec.PersonalToken, gateway: owner.Gateway.GatewayID}, nil
}

func (d OpenClawRuntimeDeps) ChannelReadiness(ctx context.Context, uid, id, gw string) (record, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	access, err := d.channelAccess(ctx, uid, id, "", true)
	if err == errBinding {
		return nil, nil
	}
	if err != nil || access == nil || access.gateway != gw {
		return nil, err
	}
	var ch record
	if err = d.mmRead(ctx, access.token, "channels/"+id, &ch); err != nil {
		return nil, err
	}
	if ch["id"] != id || positiveTime(ch["delete_at"]) > 0 {
		return nil, nil
	}
	peer := "channel"
	switch ch["type"] {
	case "O":
	case "P":
		peer = "group"
	default:
		return nil, nil
	}
	t := access.target
	out := record{"gatewayId": gw, "channelId": id, "workspaceId": t["workspaceSlug"], "project": t["projectId"], "agentId": t["agentId"], "agentMmUserId": t["agentMmUserId"], "peerKind": peer}
	runtime, err := d.DB.FleetRegistry.Get(ctx, gw)
	if err != nil {
		return nil, err
	}
	if runtime != nil && val(runtime.Runtime) == "gce-vm" {
		started := positiveTime(runtime.VM["startedAt"])
		if runtime.VM["status"] != "RUNNING" || started <= 0 {
			return nil, errDirectory
		}
		out["vmStartedAt"] = started
		now := time.Now()
		if d.Now != nil {
			now = d.Now()
		}
		if legacyCoachLogin(runtime, t, now.UnixMilli()) {
			out["legacyCoachLogin"] = true
		}
	}
	return out, nil
}

// Only a participating Fleet writer can record an explicit null for a
// legacy supervisor after probing this assignment and boot. A new guest
// waiting for its first challenge records zero, never null.
func legacyCoachLogin(runtime *platformstate.FleetRegistryRecord, target record, now int64) bool {
	h := runtime.Heartbeat
	gate, recorded := h["coachReadyForBoot"]
	observed := positiveTime(h["lastHeartbeatAt"])
	started := positiveTime(runtime.VM["startedAt"])
	mounted, _ := h["mountedCustomers"].([]any)
	slug := strField(target, "workspaceSlug")
	return recorded && gate == nil && h["coachMount"] == "" && runtime.WakeReceiptCurrent() && runtime.WakeOwnerMatches() &&
		started > 0 && observed >= started && observed <= now+5000 && now-observed <= 60000 &&
		runtime.Lifecycle == "serving" && h["status"] == "ready" && nonempty(runtime.VM, "instanceId") &&
		nonempty(target, "ownerUid") && runtime.VMInstance["ownerUid"] == target["ownerUid"] &&
		slug != "" && runtime.VMInstance["builderSlug"] == slug && len(mounted) == 1 && mounted[0] == slug
}

func (d OpenClawControlDeps) serveControlData(w http.ResponseWriter, r *http.Request, b record, s controlAccess) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if r.URL.Path == "/mattermost/channels" {
		channels, err := d.Runtime.controlCandidates(ctx, s.slug)
		if err != nil {
			server.WriteError(w, 503, "channels_unavailable")
			return
		}
		server.WriteJSON(w, 200, channels)
		return
	}
	uid := s.uid
	var author record
	if channel := strField(b, "channelId"); channel != "" {
		active := r.URL.Path == "/profile" || b["requireActiveLedger"] == true
		access, err := d.Runtime.channelAccess(ctx, uid, channel, s.slug, active)
		switch {
		case err == errBinding:
			server.WriteError(w, 403, "channel-unavailable")
			return
		case err != nil:
			server.WriteError(w, 503, "channel-unavailable")
			return
		case access == nil || access.gateway != b["gatewayId"]:
			server.WriteError(w, 404, "channel-unavailable")
			return
		}
		if r.URL.Path == "/mattermost/authorize" {
			server.WriteJSON(w, 200, record{"forbidden": false, "target": access.target, "token": access.token, "callerMmUserId": access.caller})
			return
		}
		var post record
		postID := strField(b, "postId")
		if d.Runtime.mmRead(ctx, access.token, "posts/"+postID, &post) != nil || post["channel_id"] != channel || post["id"] != postID || !mmPostIDRe.MatchString(strField(post, "user_id")) {
			server.WriteError(w, 503, "profile_unavailable")
			return
		}
		user, err := d.Runtime.Store.FindUserByMattermostUserID(ctx, strField(post, "user_id"))
		if err != nil || user != nil && !platformstate.ValidUsername(val(user.Slug)) {
			server.WriteError(w, 503, "profile_unavailable")
			return
		}
		if user == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		uid = user.UID
		author = record{"uid": uid, "username": *user.Slug, "mattermostUserId": post["user_id"]}
	}
	if d.LoadProfile == nil {
		server.WriteError(w, 503, "profile_unavailable")
		return
	}
	profile, err := d.LoadProfile(ctx, uid)
	if err != nil || profile == nil {
		server.WriteError(w, 503, "profile_unavailable")
		return
	}
	if author != nil {
		profile["author"] = author
	}
	server.WriteJSON(w, 200, profile)
}
