package brokers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (d OpenClawRuntimeDeps) mmRead(ctx context.Context, token, path string, to any) error {
	return d.mmCall(ctx, token, path, nil, to)
}

func (d OpenClawRuntimeDeps) mmCall(ctx context.Context, token, path string, post any, to any) error {
	if token == "" || d.MMInternalURL == "" {
		return errBinding
	}
	method := "GET"
	var body io.Reader
	if post != nil {
		data, err := json.Marshal(post)
		if err != nil {
			return err
		}
		method = "POST"
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(d.MMInternalURL, "/")+"/api/v4/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if post != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := d.MMHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 403 || resp.StatusCode == 404 {
		return errBinding
	}
	if resp.StatusCode != 200 && (post == nil || resp.StatusCode != 201) {
		return errMissing
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(to)
}
func (d OpenClawRuntimeDeps) mmMember(ctx context.Context, token, ch, id string) error {
	if !mmPostIDRe.MatchString(ch) || !mmPostIDRe.MatchString(id) {
		return errBinding
	}
	var member record
	if err := d.mmRead(ctx, token, "channels/"+ch+"/members/"+id, &member); err != nil {
		return err
	}
	if member["channel_id"] != ch || member["user_id"] != id {
		return errBinding
	}
	return nil
}

type conversation struct {
	scope                record
	lane                 *chatLane
	caller, agent, token string
	coach, coachToken    string
}

func (d OpenClawRuntimeDeps) conversation(ctx context.Context, uid, id, root string) (*conversation, error) {
	if !mmPostIDRe.MatchString(id) || root != "" && !mmPostIDRe.MatchString(root) {
		return nil, errBinding
	}
	lane, err := d.lane(ctx, id)
	if err != nil {
		return nil, err
	}
	if !lane.usable() {
		return nil, errBinding
	}
	owner, err := d.Store.GetUser(ctx, lane.workspace.OwnerUID)
	if err != nil {
		return nil, err
	}
	if !userAllowsInteractive(owner) || val(owner.Slug) != lane.slug || owner.Gateway == nil || owner.Gateway.GatewayID == "" {
		return nil, errBinding
	}
	caller := owner
	if uid != owner.UID {
		caller, err = d.Store.GetUser(ctx, uid)
		if err != nil {
			return nil, err
		}
	}
	if !userAllowsInteractive(caller) || !mmPostIDRe.MatchString(val(caller.MattermostUserID)) {
		return nil, errBinding
	}
	userID := *caller.MattermostUserID
	sec, err := d.Store.GetUserSecret(ctx, uid, platformstate.UserMattermostSecretID)
	if err != nil {
		return nil, err
	}
	if sec == nil || sec.PersonalToken == "" {
		return nil, errBinding
	}
	token := sec.PersonalToken
	project := ""
	if lane.project != nil && lane.project.Agent != nil {
		project = lane.pid
	}
	identity, err := d.agentIdentity(ctx, owner, project)
	if err == errMissing && project != "" {
		identity, err = d.agentIdentity(ctx, owner, "")
	}
	if err != nil {
		return nil, err
	}
	agent, coach := strField(identity, "agentId"), strField(identity, "coachMmUserId")
	var ch record
	if err = d.mmRead(ctx, token, "channels/"+id, &ch); err != nil {
		return nil, err
	}
	if ch["id"] != id || positiveTime(ch["delete_at"]) != 0 {
		return nil, errBinding
	}
	for _, member := range []string{userID, coach} {
		if err = d.mmMember(ctx, token, id, member); err != nil {
			return nil, err
		}
	}
	scope := record{"gatewayId": owner.Gateway.GatewayID, "ownerUid": owner.UID, "channelId": id, "expectedAgentId": agent}
	if root != "" {
		var post record
		if err = d.mmRead(ctx, token, "posts/"+root, &post); err != nil {
			return nil, err
		}
		if post["id"] != root || post["channel_id"] != id || post["root_id"] != "" || positiveTime(post["delete_at"]) != 0 {
			return nil, errBinding
		}
		scope["threadRootPostId"] = root
	}
	prefix := "agent:" + agent + ":mattermost:"
	switch ch["type"] {
	case "D":
		if root == "" {
			return nil, errBinding
		}
		scope["sessionKey"] = prefix + "direct:" + userID + ":thread:" + root
	case "P":
		scope["sessionKey"] = prefix + "group:" + id
	case "O":
		scope["sessionKey"] = prefix + "channel:" + id
	default:
		return nil, errBinding
	}
	return &conversation{scope: scope, lane: lane, caller: userID, agent: agent, token: token, coach: coach, coachToken: strField(identity, "coachToken")}, nil
}
func (d OpenClawRuntimeDeps) ActivityScope(ctx context.Context, uid, id, root string) (record, error) {
	access, err := d.conversation(ctx, uid, id, root)
	if err == errBinding || err == errMissing {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return access.scope, nil
}
func (d OpenClawRuntimeDeps) role(ctx context.Context, l *chatLane, uid, mmID string) (string, error) {
	if l.project != nil {
		if l.project.OwnerUID == uid {
			return "owner", nil
		}
		var rows []platformstate.WorkspaceProjectMember
		var err error
		if lister, ok := d.Store.(interface {
			ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error)
		}); ok {
			rows, err = lister.ListProjectMembers(ctx, l.slug, l.pid, uid)
		} else if d.DB != nil {
			rows, err = d.DB.Workspaces.ListProjectMembers(ctx, l.slug, l.pid, uid)
		} else {
			return "", errMissing
		}
		if err != nil || len(rows) == 0 {
			return "", err
		}
		return rows[0].Role, nil
	}
	if l.workspace.OwnerUID == uid {
		return "owner", nil
	}
	var members []platformstate.WorkspaceMember
	var err error
	if lister, ok := d.Store.(interface {
		ListWorkspaceMembers(context.Context, string) ([]platformstate.WorkspaceMember, error)
	}); ok {
		members, err = lister.ListWorkspaceMembers(ctx, l.slug)
	} else if d.DB != nil {
		members, err = d.DB.Workspaces.ListMembers(ctx, l.slug)
	} else {
		return "", errMissing
	}
	if err != nil {
		return "", err
	}
	for _, m := range members {
		if m.UID == uid && val(m.CanonicalSource) == "mattermost-general" && val(m.CanonicalState) == "active" && val(m.MattermostChannelID) != "" && val(m.MattermostUserID) == mmID {
			return m.Role, nil
		}
	}
	return "", nil
}
func (d OpenClawRuntimeDeps) modelLock(ctx context.Context, uid, gw string) (any, error) {
	if d.ReadModelAccess == nil {
		return nil, errMissing
	}
	access, err := d.ReadModelAccess(ctx, uid)
	if err != nil || access == "catalog" {
		return nil, err
	}
	if access != "house_only" {
		return nil, errMissing
	}
	links, err := d.DB.Users.SubscriptionSummaries(ctx, uid)
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		if link["status"] != "connected" {
			continue
		}
		root, err := d.Store.GetGatewayRoot(ctx, gw)
		if err != nil {
			return nil, err
		}
		if root != nil && root.GatewayClass == "isolated" && val(root.OwnerUID) == uid {
			return nil, nil
		}
	}
	cfg, err := d.DB.Config.GetPlatformConfig(ctx, "models")
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		ref := strField(cfg.Value, "freeTierModelRef")
		if label := d.ModelLabels[ref]; label != "" {
			return record{"ref": ref, "label": label}, nil
		}
	}
	return record{"ref": "platform-openai/gpt-6-luna", "label": "GPT-6 Luna"}, nil
}
func (d OpenClawRuntimeDeps) accessRoute(w http.ResponseWriter, r *http.Request, controls bool) {
	b, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	bound, ok := boundGatewayForBroker(w, r, b)
	if !ok {
		return
	}
	uid, sender, id, root := strField(b, "uid"), strField(b, "senderId"), strField(b, "channelId"), strField(b, "threadRootPostId")
	_, thread := b["threadRootPostId"]
	if !mmPostIDRe.MatchString(id) || strings.Contains(uid, "/") || thread && (controls || !mmPostIDRe.MatchString(root)) || (!controls && uid == "") || controls && (uid == "" && !mmPostIDRe.MatchString(sender) || uid != "" && sender != "") {
		server.WriteError(w, 400, "invalid_activity_channel")
		return
	}
	ctx := r.Context()
	if controls && sender != "" {
		caller, err := d.Store.FindUserByMattermostUserID(ctx, sender)
		if err != nil || caller == nil {
			server.WriteError(w, 403, "forbidden")
			return
		}
		uid = caller.UID
	}
	access, err := d.conversation(ctx, uid, id, root)
	if err != nil && err != errBinding && err != errMissing {
		server.WriteError(w, 503, "conversation_unavailable")
		return
	}
	if access == nil || access.scope["gatewayId"] != bound.GatewayID {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if bound.OwnerUID == "" {
		owner, oerr := d.Store.GetUser(ctx, strField(access.scope, "ownerUid"))
		if oerr != nil {
			server.WriteError(w, 503, "conversation_unavailable")
			return
		}
		allowed, aerr := sharedAssignmentCheck(ctx, d.Store, bound, owner)
		if aerr != nil {
			server.WriteError(w, 503, "conversation_unavailable")
			return
		}
		if !allowed {
			server.WriteError(w, 403, "forbidden")
			return
		}
	}
	scope := access.scope
	w.Header().Set("Cache-Control", "no-store")
	if controls {
		if sender != "" && sender != access.caller {
			server.WriteError(w, 403, "forbidden")
			return
		}
		role, err := d.role(ctx, access.lane, uid, access.caller)
		if err != nil {
			server.WriteError(w, 503, "conversation_unavailable")
			return
		}
		scope["authorized"], scope["callerMmUserId"], scope["isOwner"] = true, access.caller, role == "owner" || scope["ownerUid"] == uid || val(access.lane.channel.CreatedBy) == uid
	} else if b["includeModelAccess"] == true {
		if scope["ownerUid"] != uid {
			server.WriteError(w, 403, "forbidden")
			return
		}
		lock, err := d.modelLock(ctx, uid, bound.GatewayID)
		if err != nil {
			scope["error"] = "model_access_unavailable"
			server.WriteJSON(w, 503, scope)
			return
		}
		scope["lockedModel"] = lock
	}
	server.WriteJSON(w, 200, scope)
}
