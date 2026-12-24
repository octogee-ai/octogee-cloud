package brokers

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var accountPattern = regexp.MustCompile("^[a-z0-9-]{1,128}$")
var targetPattern = regexp.MustCompile("^(channel|user):[a-z0-9]{26}$")

func (d OpenClawRuntimeDeps) finalReply(w http.ResponseWriter, r *http.Request) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	bound, ok := boundGatewayForBroker(w, r, body)
	if !ok {
		return
	}
	delete(body, "gatewayId")
	if len(body) != 5 || positiveTime(body["schemaVersion"]) != 1 || !accountPattern.MatchString(strField(body, "accountId")) || !nonempty(body, "sessionKey") || len(strField(body, "sessionKey")) > 512 || !targetPattern.MatchString(strField(body, "to")) || !mmPostIDRe.MatchString(strField(body, "messageId")) {
		server.WriteError(w, 422, "invalid_final_reply")
		return
	}
	err = d.notifyReply(r.Context(), bound, body)
	switch err {
	case nil:
		server.WriteJSON(w, 202, record{"accepted": true})
	case errBinding, errMissing:
		server.WriteError(w, 403, "reply_binding_denied")
	default:
		server.WriteJSON(w, 503, record{"error": "reply_notification_unavailable", "retryable": true})
	}
}

func (d OpenClawRuntimeDeps) notifyReply(ctx context.Context, bound middleware.BoundTenant, b record) error {
	gw := bound.GatewayID
	m := sessionRoute.FindStringSubmatch(strField(b, "sessionKey"))
	if m == nil {
		return errBinding
	}
	slug, pid, ok := slugFromAgentID(m[1])
	direct := m[2] == "direct"
	prefix := "channel:"
	if direct {
		prefix = "user:"
	}
	if !ok || b["accountId"] != agentAccount(slug, pid) || b["to"] != prefix+m[3] {
		return errBinding
	}
	owner, err := d.agentOwnerForBound(ctx, bound, slug)
	if err != nil {
		return err
	}
	if !mmPostIDRe.MatchString(val(owner.MattermostUserID)) {
		return errBinding
	}
	identity, err := d.agentIdentity(ctx, owner, pid)
	if err != nil {
		return err
	}
	coach, token := strField(identity, "coachMmUserId"), strField(identity, "coachToken")
	var post record
	if err = d.mmRead(ctx, token, "posts/"+strField(b, "messageId"), &post); err != nil {
		return err
	}
	id := strField(post, "channel_id")
	_, hasRoot := post["root_id"].(string)
	message, hasText := post["message"].(string)
	files, validFiles := post["file_ids"].([]any)
	rawFiles, present := post["file_ids"]
	if !hasRoot || !hasText || !present || !validFiles && rawFiles != nil || !mmPostIDRe.MatchString(id) || post["id"] != b["messageId"] || post["user_id"] != coach || positiveTime(post["delete_at"]) != 0 || (direct || m[4] != "") && post["root_id"] != m[4] || !direct && id != m[3] {
		return errBinding
	}
	for _, v := range files {
		if _, ok := v.(string); !ok {
			return errBinding
		}
	}
	var channel record
	if err = d.mmRead(ctx, token, "channels/"+id, &channel); err != nil {
		return err
	}
	if channel["id"] != id || positiveTime(channel["delete_at"]) != 0 {
		return errBinding
	}
	uid := owner.UID
	if direct {
		if pid != "" || m[3] != val(owner.MattermostUserID) || m[3] == coach || channel["type"] != "D" {
			return errBinding
		}
		var members []record
		if err = d.mmRead(ctx, token, "channels/"+id+"/members?per_page=200", &members); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, member := range members {
			if member["channel_id"] != id {
				return errBinding
			}
			seen[strField(member, "user_id")] = true
		}
		if len(members) != 2 || !seen[coach] || !seen[m[3]] {
			return errBinding
		}
	} else {
		l, err := d.lane(ctx, id)
		if err != nil {
			return err
		}
		if !l.usable() || l.slug != slug || l.pid != pid || l.owner == "" || channel["type"] != "P" || channel["name"] != l.name || val(l.workspace.MattermostTeamID) == "" || channel["team_id"] != val(l.workspace.MattermostTeamID) {
			return errBinding
		}
		uid = l.owner
		recipient, err := d.Store.GetUser(ctx, uid)
		if err != nil {
			return err
		}
		if !userAllowsInteractive(recipient) || !mmPostIDRe.MatchString(val(recipient.MattermostUserID)) || *recipient.MattermostUserID == coach {
			return errBinding
		}
		role, err := d.role(ctx, l, uid, *recipient.MattermostUserID)
		if err != nil {
			return err
		}
		if role == "" {
			return errBinding
		}
		if err := d.mmMember(ctx, token, id, *recipient.MattermostUserID); err != nil {
			return err
		}
	}
	message = strings.TrimSpace(message)
	if message == "" && len(files) > 0 {
		message = "Sent an attachment"
	}
	if message != "" && d.NotifyFinalReply != nil {
		return d.NotifyFinalReply(ctx, gw, uid, record{"defaultAgentMmUserId": coach, "channelId": id, "postId": post["id"], "message": message})
	}
	return nil
}
