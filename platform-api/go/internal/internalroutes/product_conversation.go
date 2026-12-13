package internalroutes

import (
	"context"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func activeConversation(channel *platformstate.WorkspaceChannel, includeDefault bool) bool {
	if channel.ArchivedAt != nil || channel.Kind == nil {
		return false
	}
	kind := "session"
	if channel.ChannelID == "general" {
		kind = "general"
	}
	if channel.Scope.ProjectSlug == nil {
		switch channel.ChannelID {
		case "admin":
			return false
		case "coach-dm":
			if !includeDefault {
				return false
			}
			kind = "coach-dm"
		}
	}
	return *channel.Kind == kind
}

func resolveConversationAgent(ctx context.Context, d PlatformStateAPIDeps, uid string, scope platformstate.WorkspaceChannelScope, active bool) (string, string, error) {
	slug := scope.WorkspaceSlug
	if scope.ProjectSlug != nil {
		pid := *scope.ProjectSlug
		project, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
		if err != nil {
			return "", "", err
		}
		if project != nil && active && project.CommercialLifecycleStatus != nil && *project.CommercialLifecycleStatus == "archived" {
			return "", "", nil
		}
		if project != nil && project.Agent != nil {
			agent, err := d.Store.GetUserSecret(ctx, uid, platformstate.ProjectAgentSecretPrefix+pid)
			if err != nil {
				return "", "", err
			}
			if agent != nil && agent.PersonalToken != "" && agent.MattermostUserID != nil && mmID.MatchString(*agent.MattermostUserID) {
				return "octogee-" + projectAgentName(slug, pid), *agent.MattermostUserID, nil
			}
		}
	}
	agent, err := d.Store.GetUserSecret(ctx, uid, platformstate.DefaultAgentMattermostSecretID)
	if err != nil || agent == nil || agent.MattermostUserID == nil || !mmID.MatchString(*agent.MattermostUserID) {
		return "", "", err
	}
	return "octogee-" + slug + "-coach", *agent.MattermostUserID, nil
}

func authorizeConversation(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	b, err := server.ReadJSONMap(r)
	uid, id, slug := bodyString(b, "uid"), bodyString(b, "channelId"), bodyString(b, "workspaceSlug")
	active, a := b["requireActiveLedger"].(bool)
	includeDefault, i := b["includeDefaultAgentConversation"].(bool)
	_, setActive := b["requireActiveLedger"]
	_, setInclude := b["includeDefaultAgentConversation"]
	if err != nil || !isSafeUID(uid) || !mmID.MatchString(id) || b["workspaceSlug"] != nil && !platformstate.ValidUsername(slug) || setActive && !a || setInclude && !i {
		server.WriteError(w, 400, "invalid_conversation_authorize_input")
		return
	}
	ctx := r.Context()
	fail := func(code int, reason string) {
		server.WriteJSON(w, code, map[string]any{"error": reason, "authorized": false})
	}
	missing := func() { fail(404, "not_found") }
	unavailable := func() { fail(503, "store_unavailable") }
	channel, err := d.Store.FindChannelByMattermostID(ctx, id)
	if err != nil {
		unavailable()
		return
	}
	if channel == nil || channel.MattermostChannelID == nil || *channel.MattermostChannelID != id || slug != "" && slug != channel.Scope.WorkspaceSlug || active && !activeConversation(channel, includeDefault) {
		missing()
		return
	}
	workspace, err := d.Store.GetWorkspace(ctx, channel.Scope.WorkspaceSlug)
	if err != nil {
		unavailable()
		return
	}
	if workspace == nil || workspace.OwnerUID == "" {
		missing()
		return
	}
	agent, agentMM, err := resolveConversationAgent(ctx, d, workspace.OwnerUID, channel.Scope, active)
	if err != nil {
		unavailable()
		return
	}
	if agent == "" {
		missing()
		return
	}
	caller, err := d.Store.GetUser(ctx, uid)
	if err != nil {
		unavailable()
		return
	}
	if caller == nil || caller.MattermostUserID == nil || !mmID.MatchString(*caller.MattermostUserID) {
		missing()
		return
	}
	credential, err := d.Store.GetUserSecret(ctx, uid, platformstate.UserMattermostSecretID)
	if err != nil {
		unavailable()
		return
	}
	if credential == nil || credential.PersonalToken == "" {
		missing()
		return
	}
	if d.ChatHost == nil {
		fail(503, "chat_unavailable")
		return
	}
	kind, status, err := d.ChatHost.VerifyConversation(ctx, credential.PersonalToken, *caller.MattermostUserID, id)
	if err != nil {
		fail(502, "channel_lookup_failed")
		return
	}
	switch status {
	case 403:
		fail(403, "forbidden")
		return
	case 404:
		missing()
		return
	case 410:
		fail(404, "channel_deleted")
		return
	}
	peer := "channel"
	if kind == "D" {
		peer = "direct"
	} else if kind == "P" {
		peer = "group"
	}
	server.WriteJSON(w, 200, map[string]any{"authorized": true, "ownerUid": workspace.OwnerUID, "workspaceSlug": channel.Scope.WorkspaceSlug, "projectId": channel.Scope.ProjectSlug, "agentId": agent, "agentMmUserId": agentMM, "callerMmUserId": *caller.MattermostUserID, "channelId": id, "channelType": kind, "peerKind": peer})
}
