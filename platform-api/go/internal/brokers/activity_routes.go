package brokers

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var sessionRoute = regexp.MustCompile("^agent:(octogee-[a-z0-9-]+-coach):mattermost:(channel|group|direct):([a-z0-9]{26})(?::thread:([a-z0-9]{26}))?$")
var errBinding = errors.New("binding denied")
var errMissing = errors.New("not found")

func slugFromAgentID(agentID string) (slug, project string, ok bool) {
	name, prefix := strings.CutPrefix(agentID, "octogee-")
	name, suffix := strings.CutSuffix(name, "-coach")
	slug, project, hasProject := strings.Cut(name, "-proj-")
	return slug, project, prefix && suffix && platformstate.ValidUsername(slug) && (!hasProject || projectIDRe.MatchString(project))
}

func agentAccount(slug, project string) string {
	if project == "" {
		return slug + "-coach"
	}
	return slug + "-proj-" + project
}

func (d OpenClawRuntimeDeps) agentOwner(ctx context.Context, gw, slug string) (*platformstate.PlatformUserRecord, error) {
	u, err := d.Store.FindUserBySlug(ctx, slug)
	if err != nil {
		return nil, err
	}
	if !userAllowsInteractive(u) || u.Gateway == nil || u.Gateway.GatewayID != gw || val(u.Slug) != slug {
		return nil, errBinding
	}
	return u, nil
}

func (d OpenClawRuntimeDeps) agentOwnerForBound(ctx context.Context, bound middleware.BoundTenant, slug string) (*platformstate.PlatformUserRecord, error) {
	u, err := d.agentOwner(ctx, bound.GatewayID, slug)
	if err != nil {
		return nil, err
	}
	if !sharedAssignmentAllowsBroker(ctx, d.Store, bound, u) {
		return nil, errBinding
	}
	return u, nil
}

func (d OpenClawRuntimeDeps) agentIdentity(ctx context.Context, user *platformstate.PlatformUserRecord, project string) (record, error) {
	secret, scope := platformstate.DefaultAgentMattermostSecretID, "workspace"
	slug := val(user.Slug)
	id := "octogee-" + slug + "-coach"
	if project != "" {
		secret = platformstate.ProjectAgentSecretPrefix + project
		scope = project
		id = "octogee-" + slug + "-proj-" + project + "-coach"
	}
	sec, err := d.Store.GetUserSecret(ctx, user.UID, secret)
	if err != nil {
		return nil, err
	}
	if sec == nil || sec.PersonalToken == "" || !mmPostIDRe.MatchString(val(sec.MattermostUserID)) {
		return nil, errMissing
	}
	out := record{"agentId": id, "uid": user.UID, "workspaceSlug": slug, "projectSlug": scope, "coachToken": sec.PersonalToken, "coachMmUserId": *sec.MattermostUserID}
	if ownerMM := val(user.MattermostUserID); mmPostIDRe.MatchString(ownerMM) {
		out["ownerMmUserId"] = ownerMM
	}
	return out, nil
}

type chatLane struct {
	channel                     *platformstate.WorkspaceChannel
	workspace                   *platformstate.WorkspaceRecord
	project                     *platformstate.WorkspaceProject
	slug, pid, doc, name, owner string
}

func (d OpenClawRuntimeDeps) lane(ctx context.Context, id string) (*chatLane, error) {
	if !mmPostIDRe.MatchString(id) || (d.DB == nil && d.Store == nil) {
		return nil, errMissing
	}
	var ch *platformstate.WorkspaceChannel
	var err error
	if finder, ok := d.Store.(interface {
		FindChannelByMattermostID(context.Context, string) (*platformstate.WorkspaceChannel, error)
	}); ok {
		ch, err = finder.FindChannelByMattermostID(ctx, id)
	} else if d.DB != nil {
		ch, err = d.DB.Workspaces.FindChannelByMattermostID(ctx, id)
	} else {
		return nil, errMissing
	}
	if err != nil {
		return nil, err
	}
	if ch == nil || val(ch.MattermostChannelID) != id {
		return nil, errMissing
	}
	l := &chatLane{channel: ch, slug: ch.Scope.WorkspaceSlug, pid: val(ch.Scope.ProjectSlug)}
	l.workspace, err = d.Store.GetWorkspace(ctx, l.slug)
	if err != nil {
		return nil, err
	}
	if l.workspace == nil {
		return nil, errMissing
	}
	l.owner = l.workspace.OwnerUID
	l.doc = "workspaces/" + l.slug
	prefix := l.slug
	if l.pid != "" {
		l.project, err = d.Store.GetWorkspaceProject(ctx, l.slug, l.pid)
		if err != nil {
			return nil, err
		}
		if l.project == nil {
			return nil, errMissing
		}
		l.owner = l.project.OwnerUID
		prefix += "-proj-" + l.pid
		l.doc += "/projects/" + l.pid
	}
	l.doc += "/channels/" + ch.ChannelID
	if !receiptDoc.MatchString(l.doc) {
		return nil, errBinding
	}
	l.name = prefix + "-" + ch.ChannelID
	if l.pid == "" && ch.ChannelID == "coach-dm" {
		l.name = prefix + "-coach"
	}
	if val(ch.Kind) == "session" {
		l.owner = val(ch.CreatedBy)
	}
	return l, nil
}

func (l *chatLane) usable() bool {
	if l.channel.ArchivedAt != nil || l.project != nil && val(l.project.CommercialLifecycleStatus) == "archived" {
		return false
	}
	expected := "session"
	if l.channel.ChannelID == "general" {
		expected = "general"
	}
	if l.pid == "" {
		switch l.channel.ChannelID {
		case "admin":
			return false
		case "coach-dm":
			expected = "coach-dm"
		}
	}
	return val(l.channel.Kind) == expected
}

func (l *chatLane) target() record {
	return record{"primaryChannelId": val(l.channel.MattermostChannelID), "channelDocPath": l.doc, "expectedChannelType": "P", "expectedChannelName": l.name, "expectedChannelTeamId": val(l.workspace.MattermostTeamID)}
}

func (d OpenClawRuntimeDeps) lookupActivity(ctx context.Context, bound middleware.BoundTenant, op string, b record) (record, error) {
	agent := strField(b, "agentId")
	slug, pid, ok := slugFromAgentID(agent)
	channel := strField(b, "channelId")
	switch op {
	case "direct-conversation-target":
		return nil, errBinding
	case "channel-target", "channel-owner":
		if op == "channel-target" {
			channel = strField(b, "primaryChannelId")
		}
		lane, err := d.lane(ctx, channel)
		if err != nil {
			return nil, err
		}
		if _, err = d.agentOwnerForBound(ctx, bound, lane.slug); err != nil {
			return nil, err
		}
		if op == "channel-target" {
			return record{"target": record{"primaryChannelId": channel, "channelDocPath": lane.doc}}, nil
		}
		if lane.owner == "" {
			return nil, errMissing
		}
		return record{"ownerUid": lane.owner}, nil
	}
	if !ok {
		return nil, errBinding
	}
	user, err := d.agentOwnerForBound(ctx, bound, slug)
	if err != nil {
		return nil, err
	}
	if op == "agent-identity" {
		identity, err := d.agentIdentity(ctx, user, pid)
		if err != nil {
			return nil, err
		}
		return record{"identity": identity}, nil
	}
	if op != "session-context" {
		channel = strField(b, "conversationId")
	}
	if op != "conversation-target" && b["accountId"] != agentAccount(slug, pid) {
		return nil, errBinding
	}
	if op == "session-context" && (nonempty(b, "senderId") || nonempty(b, "sessionKey")) {
		return nil, errBinding
	}
	if op == "dispatch-context" {
		route := sessionRoute.FindStringSubmatch(strField(b, "sessionKey"))
		if route == nil || route[1] != agent || route[2] == "direct" || route[3] != channel || !mmPostIDRe.MatchString(strField(b, "senderId")) {
			return nil, errBinding
		}
	}
	lane, err := d.lane(ctx, channel)
	if err != nil {
		return nil, err
	}
	if lane.slug != slug || lane.pid != pid || pid == "" && lane.channel.ChannelID == "admin" {
		return nil, errBinding
	}
	if !lane.usable() {
		return nil, errMissing
	}
	if op == "conversation-target" {
		if val(lane.workspace.MattermostTeamID) == "" {
			return nil, errMissing
		}
		return record{"target": lane.target()}, nil
	}
	if op == "dispatch-context" && lane.channel.ChannelID == "coach-dm" && (user.UID != lane.workspace.OwnerUID || val(user.MattermostUserID) != b["senderId"]) {
		return nil, errBinding
	}
	out := record{"authorized": true}
	if op == "session-context" && val(lane.channel.Kind) == "session" && val(lane.channel.Purpose) != "" {
		out["purpose"] = *lane.channel.Purpose
	}
	return out, nil
}

func (d OpenClawRuntimeDeps) activityRoute(w http.ResponseWriter, r *http.Request, op string) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	bound, ok := boundGatewayForBroker(w, r, body)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	out, err := d.lookupActivity(r.Context(), bound, op, body)
	switch err {
	case nil:
		server.WriteJSON(w, 200, out)
	case errBinding:
		server.WriteError(w, 403, "forbidden")
	case errMissing:
		server.WriteError(w, 404, "not_found")
	default:
		server.WriteError(w, 503, "activity_unavailable")
	}
}
