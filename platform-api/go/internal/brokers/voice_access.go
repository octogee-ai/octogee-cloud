package brokers

import (
	"context"
	"strings"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/voice"
)

func (d OpenClawRuntimeDeps) VoiceChannel(ctx context.Context, uid, id string) (*voice.VoiceChannelScope, error) {
	return d.VoiceConversation(ctx, uid, id, "")
}

func (d OpenClawRuntimeDeps) VoiceConversation(ctx context.Context, uid, id, root string) (*voice.VoiceChannelScope, error) {
	c, err := d.conversation(ctx, uid, id, root)
	if err == errBinding || err == errMissing {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := d.authorizeVoice(ctx, c, uid); err != nil {
		if err == errBinding {
			return nil, nil
		}
		return nil, err
	}
	gw, owner := strField(c.scope, "gatewayId"), strField(c.scope, "ownerUid")
	scope := &voice.VoiceChannelScope{
		UID: uid, GatewayID: gw, WorkspaceSlug: c.lane.slug, OwnerUID: owner, ChannelID: id, ThreadRootPostID: root,
		SessionKey: strField(c.scope, "sessionKey"), AgentID: c.agent, CallerMMUserID: c.caller, AgentMMUserID: c.coach,
	}
	scope.NativeInterrupt, err = d.nativeAccess(ctx, scope, true)
	if err != nil {
		return nil, err
	}
	scope.Post = func(ctx context.Context, asAgent bool, message string, props record) (record, error) {
		token := c.token
		if asAgent {
			token = c.coachToken
		}
		var result record
		err := d.mmCall(ctx, token, "posts", record{"channel_id": id, "root_id": root, "message": message, "props": props}, &result)
		return result, err
	}
	return scope, nil
}

func (d OpenClawRuntimeDeps) StartVoiceConversation(ctx context.Context, uid, id, root string) (*voice.VoiceChannelScope, error) {
	scope, err := d.VoiceConversation(ctx, uid, id, root)
	if err != nil || scope == nil || root != "" {
		return scope, err
	}
	out, err := scope.Post(ctx, true, "🎙 Voice conversation", record{"octogee": record{"kind": "voice-conversation", "participantMmUserId": scope.CallerMMUserID}})
	if err != nil {
		return nil, err
	}
	thread := strField(out, "id")
	if !mmPostIDRe.MatchString(thread) || out["channel_id"] != id || out["root_id"] != "" || out["user_id"] != scope.AgentMMUserID {
		return nil, errBinding
	}
	return d.VoiceConversation(ctx, uid, id, thread)
}

func (d OpenClawRuntimeDeps) authorizeVoice(ctx context.Context, c *conversation, uid string) error {
	if strings.Contains(strField(c.scope, "sessionKey"), ":direct:") {
		return errBinding
	}
	_, pid, ok := slugFromAgentID(c.agent)
	if !ok || pid != c.lane.pid {
		return errBinding
	}
	role, err := d.role(ctx, c.lane, uid, c.caller)
	if err != nil {
		return err
	}
	if role == "" {
		return errBinding
	}
	gw, owner := strField(c.scope, "gatewayId"), strField(c.scope, "ownerUid")
	g, err := d.Store.GetGatewayRoot(ctx, gw)
	if err != nil {
		return err
	}
	if g == nil || g.DesiredStatus != "running" || g.GatewayClass != "shared" && (val(g.OwnerUID) != owner || val(g.BuilderSlug) != c.lane.slug) {
		return errBinding
	}
	assignment, err := d.DB.Gateways.GetAssignment(ctx, gw, owner)
	if err != nil {
		return err
	}
	if assignment == nil || assignment.Slug != c.lane.slug || assignment.State != "serving" {
		return errBinding
	}

	return nil
}

func (d OpenClawRuntimeDeps) nativeAccess(ctx context.Context, s *voice.VoiceChannelScope, interrupt bool) (bool, error) {
	if d.ReadSizingKey == nil {
		return false, nil
	}
	root, err := d.Store.GetGatewayRoot(ctx, s.GatewayID)
	if err != nil || !publicroutes.PerUserControlIdentity(root) || interrupt && !publicroutes.ControlUIAccessEnabled(root) {
		return false, err
	}
	owner, err := d.Store.GetUser(ctx, s.OwnerUID)
	if err != nil || !userAllowsInteractive(owner) || owner.Gateway == nil || owner.Gateway.GatewayID != s.GatewayID || val(owner.Slug) != s.WorkspaceSlug {
		return false, err
	}
	key, err := d.ReadSizingKey(ctx, s.OwnerUID)
	if err != nil || key == "" {
		return false, err
	}
	current, err := d.Store.GetUser(ctx, s.OwnerUID)
	return current != nil && current.Revision == owner.Revision, err
}

func (d OpenClawRuntimeDeps) ToolConversation(ctx context.Context, claim publicroutes.ToolConversationClaim) (record, error) {
	s, err := d.VoiceConversation(ctx, claim.UID, claim.ChannelID, claim.ThreadRootPostID)
	if err != nil || s == nil || s.GatewayID != claim.GatewayID || s.AgentID != "octogee-"+s.WorkspaceSlug+"-coach" {
		return nil, err
	}
	if !s.NativeInterrupt {
		allowed, err := d.nativeAccess(ctx, s, false)
		if err != nil || !allowed {
			return nil, err
		}
	}
	result := record{"uid": claim.UID, "gatewayId": s.GatewayID, "workspaceSlug": s.WorkspaceSlug, "channelId": s.ChannelID, "callerMmUserId": s.CallerMMUserID}
	if claim.Purpose != "control" {
		result["agentId"] = s.AgentID
		result["sessionKey"] = s.SessionKey
		if claim.ThreadRootPostID != "" {
			result["threadRootPostId"] = s.ThreadRootPostID
		}
	}
	return result, nil
}
