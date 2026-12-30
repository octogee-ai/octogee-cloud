package chatproxy

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type fields = map[string]any

var nativeID = regexp.MustCompile("^[a-z0-9]{26}$")
var nativeAccount = regexp.MustCompile("^[a-z0-9-]{1,128}$")
var nativeTo = regexp.MustCompile("^(channel|user):[a-z0-9]{26}$")

func field(m fields, k string) string { s, _ := m[k].(string); return s }
func nativeJSON(w http.ResponseWriter, status int, v fields) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func (p *ChatProxy) handleNative(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(p.cfg.Getenv("OPENCLAW_GATEWAY_TOKEN"))
	b, ok := p.cfg.RuntimeBroker.(*HTTPRuntimeBroker)
	if tok == "" || !ok || b == nil {
		auth.WriteJSONError(w, 503, "service_unavailable")
		return
	}
	if r.Method != "POST" {
		auth.WriteJSONError(w, 405, "method_not_allowed")
		return
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	host = strings.TrimPrefix(host, "::ffff:")
	if (host != "127.0.0.1" && host != "::1") || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+tok)) != 1 {
		auth.WriteJSONError(w, 401, "unauthorized")
		return
	}
	if r.URL.Path == ActivityIntakePath {
		p.activity(w, r, b)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		auth.WriteJSONError(w, 413, "body_too_large")
		return
	}
	var in fields
	if json.Unmarshal(raw, &in) != nil {
		auth.WriteJSONError(w, 422, "invalid_json")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if r.URL.Path == NativeTurnPath {
		if err := p.nativeTurn(ctx, b, in); err != nil {
			var problem activityProblem
			if !errors.As(err, &problem) {
				problem = unavailable
			}
			auth.WriteJSONError(w, problem.status, problem.code)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path == DirectActivityTargetPath {
		if !validDirect(in) {
			auth.WriteJSONError(w, 422, "invalid_direct_activity_target")
			return
		}
		target, err := b.directTarget(ctx, p.cfg.MMInternalURL, in)
		switch {
		case err != nil:
			nativeJSON(w, 503, fields{"error": "direct_activity_target_unavailable", "retryable": true})
		case target == nil:
			auth.WriteJSONError(w, 404, "not_found")
		default:
			nativeJSON(w, 200, fields{"target": target})
		}
		return
	}
	if len(in) != 5 || in["schemaVersion"] != float64(1) || !nativeAccount.MatchString(field(in, "accountId")) || len(field(in, "sessionKey")) == 0 || len(field(in, "sessionKey")) > 512 || !nativeTo.MatchString(field(in, "to")) || !nativeID.MatchString(field(in, "messageId")) {
		auth.WriteJSONError(w, 422, "invalid_final_reply")
		return
	}
	status, _, err := b.post(ctx, "/internal/openclaw/notifications/final-reply", in, map[int]bool{202: true, 403: true})
	switch {
	case err != nil:
		nativeJSON(w, 503, fields{"error": "reply_notification_unavailable", "retryable": true})
	case status == 403:
		auth.WriteJSONError(w, 403, "reply_binding_denied")
	default:
		nativeJSON(w, 202, fields{"accepted": true})
	}
}

func validDirect(in fields) bool {
	agent := field(in, "agentId")
	if agent == "" || strings.ContainsAny(agent, ": \n\r\t") {
		return false
	}
	count := 5
	if _, ok := in["nativeChannelId"]; ok {
		count++
		if !nativeID.MatchString(field(in, "nativeChannelId")) {
			return false
		}
	}
	for _, k := range []string{"ownerUserId", "rootPostId", "inboundPostId"} {
		if !nativeID.MatchString(field(in, k)) {
			return false
		}
	}
	return len(in) == count && in["sessionKey"] == "agent:"+agent+":mattermost:direct:"+field(in, "ownerUserId")+":thread:"+field(in, "rootPostId")
}

func (b *HTTPRuntimeBroker) activityRecord(ctx context.Context, path string, body fields, key string) (fields, error) {
	code, raw, err := b.post(ctx, "/internal/openclaw/activity/"+path, body, map[int]bool{200: true, 404: true, 403: true})
	if err != nil || code != 200 {
		return nil, err
	}
	var response fields
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	result, _ := response[key].(fields)
	return result, nil
}

type activityMM struct{ base, token string }

func (m activityMM) get(ctx context.Context, path string, to any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(m.base, "/")+"/api/v4/"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.token)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return missingActivityObject
	}
	if resp.StatusCode != 200 {
		return errors.New("mattermost read failed")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(to)
}
func pair(ids []any, a, b string) bool {
	return a != b && len(ids) == 2 && (ids[0] == a && ids[1] == b || ids[1] == a && ids[0] == b)
}
func (m activityMM) verifyDirect(ctx context.Context, channelID, owner, coach string) (bool, error) {
	var ch fields
	if err := m.get(ctx, "channels/"+channelID, &ch); err != nil {
		return false, err
	}
	if ch["id"] != channelID || ch["type"] != "D" || ch["delete_at"] != float64(0) {
		return false, nil
	}
	var members []fields
	if err := m.get(ctx, "channels/"+channelID+"/members?per_page=200", &members); err != nil {
		return false, err
	}
	var ids []any
	for _, member := range members {
		if member["channel_id"] != channelID {
			return false, nil
		}
		ids = append(ids, member["user_id"])
	}
	return pair(ids, owner, coach), nil
}
func (b *HTTPRuntimeBroker) directTarget(ctx context.Context, base string, in fields) (fields, error) {
	agent, owner, root, post := field(in, "agentId"), field(in, "ownerUserId"), field(in, "rootPostId"), field(in, "inboundPostId")
	identity, err := b.activityRecord(ctx, "agent-identity", fields{"agentId": agent}, "identity")
	if err != nil {
		return nil, err
	}
	coach, token := field(identity, "coachMmUserId"), field(identity, "coachToken")
	if identity["agentId"] != agent || !nativeID.MatchString(coach) || coach == owner || token == "" {
		return nil, nil
	}
	mm := activityMM{base, token}
	var inbound fields
	if err := mm.get(ctx, "posts/"+post, &inbound); err != nil {
		return nil, err
	}
	channel := field(inbound, "channel_id")
	if inbound["id"] != post || inbound["user_id"] != owner || !nativeID.MatchString(channel) || in["nativeChannelId"] != nil && in["nativeChannelId"] != channel {
		return nil, nil
	}
	rootPost := inbound
	if root != post {
		if inbound["root_id"] != root {
			return nil, nil
		}
		rootPost = nil
		if err := mm.get(ctx, "posts/"+root, &rootPost); err != nil {
			return nil, err
		}
	}
	if rootPost["id"] != root || rootPost["user_id"] != owner || rootPost["channel_id"] != channel || rootPost["root_id"] != "" {
		return nil, nil
	}
	target, err := b.activityRecord(ctx, "direct-conversation-target", fields{"agentId": agent, "conversationId": channel, "ownerUserId": owner}, "target")
	if err != nil {
		return nil, err
	}
	ids, _ := target["expectedMemberIds"].([]any)
	if target["primaryChannelId"] != channel || target["expectedChannelType"] != "D" || !pair(ids, owner, coach) {
		return nil, nil
	}
	if ok, err := mm.verifyDirect(ctx, channel, owner, coach); !ok || err != nil {
		return nil, err
	}
	return fields{"sessionKey": in["sessionKey"], "agentId": agent, "conversationId": channel, "rootPostId": root}, nil
}

var agentPattern = regexp.MustCompile("^octogee-[a-z0-9-]+-coach$")
var grantPattern = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")

func (c ActivityConversation) valid() bool {
	if c.OwnerUID == "" || strings.Contains(c.OwnerUID, "/") || !nativeID.MatchString(c.ChannelID) || !agentPattern.MatchString(c.ExpectedAgentID) || c.ThreadRootPostID != "" && !nativeID.MatchString(c.ThreadRootPostID) {
		return false
	}
	prefix := "agent:" + c.ExpectedAgentID + ":mattermost:"
	if c.SessionKey == prefix+"group:"+c.ChannelID || c.SessionKey == prefix+"channel:"+c.ChannelID {
		return true
	}
	peer, ok := strings.CutPrefix(c.SessionKey, prefix+"direct:")
	id, thread, hasThread := strings.Cut(peer, ":thread:")
	return ok && hasThread && nativeID.MatchString(id) && thread != "" && thread == c.ThreadRootPostID
}
func (out RedeemedOpenClawWS) validScopes(purpose string) bool {
	if c := out.ActivityConversation; c != nil && (!c.valid() || c.GatewayID != out.GatewayID || c.ExpectedAgentID != out.ExpectedAgentID) {
		return false
	}
	if purpose != "voice-ws" {
		return true
	}
	v := out.VoiceConversation
	if v == nil || !grantPattern.MatchString(out.VoiceGrant) || out.VoiceGrantExpiresAt <= time.Now().UnixMilli() || len(v.OwnerUID) > 128 || !nativeID.MatchString(v.ThreadRootPostID) {
		return false
	}
	slug, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(out.ExpectedAgentID, "octogee-"), "-coach"), "-proj-")
	return slug != "" && len(slug) <= 64 && slug == v.WorkspaceSlug && (ActivityConversation{OwnerUID: v.OwnerUID, ChannelID: v.ChannelID, SessionKey: v.SessionKey, ExpectedAgentID: out.ExpectedAgentID}).valid()
}
