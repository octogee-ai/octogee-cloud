package voice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type fields = map[string]any

var (
	errGrant       = errors.New("voice_grant_forbidden")
	errPending     = errors.New("pending")
	errConflict    = errors.New("conflict")
	errFailed      = errors.New("failed")
	errLimit       = errors.New("limit")
	errReplay      = errors.New("posted")
	turnIDRe       = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
	transcriptIDRe = regexp.MustCompile("^[A-Za-z0-9:_-]{1,256}$")
	ingressRe      = regexp.MustCompile("^[!-~]{1,512}$")
)

func field(m fields, k string) string { s, _ := m[k].(string); return s }
func validGrant(t *platformstate.GatewayTicket, gw string, now int64, end bool) bool {
	if t == nil || gw == "" || gw != t.GatewayID || t.UID == "" || t.Grant["purpose"] != "voice.turn.post" {
		return false
	}
	var created int64
	switch v := t.Grant["createdAt"].(type) {
	case float64:
		created = int64(v)
	case int64:
		created = v
	case json.Number:
		created, _ = v.Int64()
	}
	_, ok := t.Grant["turns"].(fields)
	return ok && created > 0 && created <= now && created < t.ExpiresAt && t.ExpiresAt-created <= voiceGrantTTL.Milliseconds() && (end || t.ExpiresAt > now && t.Grant["revokedAt"] == nil)
}
func (s *VoiceChannelScope) matches(t *platformstate.GatewayTicket) bool {
	g := t.Grant
	return s != nil && s.UID == t.UID && s.GatewayID == t.GatewayID && s.OwnerUID == g["ownerUid"] && s.WorkspaceSlug == g["workspaceSlug"] && s.AgentID == g["agentId"] && s.SessionKey == g["sessionKey"] && s.ChannelID == g["channelId"] && s.ThreadRootPostID == g["threadRootPostId"] && mmIDRe.MatchString(s.CallerMMUserID) && (g["callerMmUserId"] == nil || g["callerMmUserId"] == s.CallerMMUserID)
}

func (d VoiceConversationDeps) live(ctx context.Context, t *platformstate.GatewayTicket) (*VoiceChannelScope, error) {
	ch, root := field(t.Grant, "channelId"), field(t.Grant, "threadRootPostId")
	if d.ResolveConversation == nil || !mmIDRe.MatchString(ch) || !mmIDRe.MatchString(root) {
		return nil, errGrant
	}
	s, err := d.ResolveConversation(ctx, t.UID, ch, root)
	if err != nil || !s.matches(t) {
		return nil, errGrant
	}
	return s, nil
}
func (d VoiceConversationDeps) grantOperation(w http.ResponseWriter, r *http.Request, op string, now func() time.Time) {
	w.Header().Set("Cache-Control", "no-store")
	deny := func() { server.WriteError(w, 403, errGrant.Error()) }
	ctx := r.Context()
	b, err := server.ReadJSONMap(r)
	tenant, ok := middleware.BoundTenantFromContext(ctx)
	id, valid := voiceGrantHash(field(b, "voiceGrant"))
	sid := field(b, "sessionId")
	_, hasSession := b["sessionId"]
	if !ok || tenant.Kind != "gateway" || err != nil || d.Store == nil || !valid || ((op != "end" || hasSession) && sid == "") || len(sid) > 128 || strings.Contains(sid, "/") {
		deny()
		return
	}
	for k := range b {
		if k == "sessionId" || k == "voiceGrant" || op == "turn" && (k == "turnId" || k == "text" || k == "ingressToken") || op == "archive" && (k == "entries" || k == "truncated") {
			continue
		}
		deny()
		return
	}
	gw := tenant.GatewayID
	check := func(t *platformstate.GatewayTicket) bool {
		if !validGrant(t, gw, now().UnixMilli(), op == "end") {
			return false
		}
		session := t.Grant["sessionId"]
		return op == "end" && sid == "" || session == sid || session == nil && (op == "bind" || op == "end")
	}
	if op == "end" {
		if err := d.Store.UpdateGrant(ctx, id, func(t *platformstate.GatewayTicket) error {
			if !check(t) {
				return errGrant
			}
			if t.Grant["revokedAt"] == nil {
				t.Grant["revokedAt"] = now().UnixMilli()
			}
			return nil
		}); err != nil {
			deny()
			return
		}
		server.WriteJSON(w, 200, fields{"revoked": true})
		return
	}
	t, err := d.Store.GetGatewayTicket(ctx, id)
	if err != nil || !check(t) {
		deny()
		return
	}
	s, err := d.live(ctx, t)
	if err != nil {
		deny()
		return
	}
	if op == "bind" {
		if err := d.Store.UpdateGrant(ctx, id, func(cur *platformstate.GatewayTicket) error {
			if !check(cur) || !s.matches(cur) || cur.ExpiresAt != t.ExpiresAt {
				return errGrant
			}
			cur.Grant["sessionId"] = sid
			cur.Grant["callerMmUserId"] = s.CallerMMUserID
			return nil
		}); err != nil {
			deny()
			return
		}
		server.WriteJSON(w, 200, struct {
			*VoiceChannelScope
			SessionID string `json:"sessionId"`
			ExpiresAt int64  `json:"expiresAt"`
		}{s, sid, t.ExpiresAt})
		return
	}
	task := prepareVoicePost(op, b, s.CallerMMUserID)
	if task == nil {
		server.WriteError(w, 400, "invalid_voice_"+op)
		return
	}
	var replay fields
	err = d.Store.UpdateGrant(ctx, id, func(cur *platformstate.GatewayTicket) error {
		if !check(cur) || !s.matches(cur) || cur.Grant["callerMmUserId"] != s.CallerMMUserID {
			return errGrant
		}
		receipts := task.receipts(cur)
		if rec, exists := receipts[task.id].(fields); exists {
			if rec["digest"] != task.digest {
				return errConflict
			}
			switch rec["state"] {
			case "posted":
				replay, _ = rec["post"].(fields)
				return errReplay
			case "failed":
				return errFailed
			default:
				return errPending
			}
		}
		if op == "turn" && len(receipts) >= voiceGrantMaxTurns {
			return errLimit
		}
		receipts[task.id] = fields{"digest": task.digest, "state": "pending"}
		return nil
	})
	switch {
	case errors.Is(err, errReplay):
		if replay == nil || replay["channelId"] != s.ChannelID || replay["threadRootPostId"] != s.ThreadRootPostID || replay["userId"] != task.author(s) {
			deny()
			return
		}
		server.WriteJSON(w, 200, replay)
		return
	case errors.Is(err, errPending), errors.Is(err, errConflict):
		server.WriteError(w, 409, "voice_"+op+"_"+err.Error())
		return
	case errors.Is(err, errLimit):
		server.WriteError(w, 429, "voice_turn_limit")
		return
	case errors.Is(err, errFailed):
		server.WriteError(w, 502, "voice_"+op+"_failed")
		return
	case err != nil:
		deny()
		return
	}
	result, postErr := task.deliver(ctx, d, t)
	receipt := fields{"digest": task.digest, "state": "failed"}
	if postErr == nil {
		receipt["state"] = "posted"
		receipt["post"] = result
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = d.Store.UpdateGrant(finish, id, func(cur *platformstate.GatewayTicket) error {
		if !validGrant(cur, gw, now().UnixMilli(), true) || !s.matches(cur) || cur.Grant["sessionId"] != sid {
			return errGrant
		}
		receipts := task.receipts(cur)
		rec, _ := receipts[task.id].(fields)
		if rec["digest"] != task.digest || rec["state"] != "pending" {
			return errGrant
		}
		receipts[task.id] = receipt
		return nil
	})
	if postErr != nil || err != nil {
		server.WriteError(w, 502, "voice_"+op+"_failed")
		return
	}
	server.WriteJSON(w, 200, result)
}

type voicePost struct {
	id, digest, message string
	asAgent             bool
	props               fields
}

func (p *voicePost) author(s *VoiceChannelScope) string {
	if p.asAgent {
		return s.AgentMMUserID
	}
	return s.CallerMMUserID
}
func (p *voicePost) receipts(t *platformstate.GatewayTicket) fields {
	if p.asAgent {
		return t.Grant
	}
	return t.Grant["turns"].(fields)
}
func (p *voicePost) deliver(ctx context.Context, d VoiceConversationDeps, t *platformstate.GatewayTicket) (fields, error) {
	fresh, err := d.live(ctx, t)
	if err != nil || fresh.Post == nil {
		return nil, errGrant
	}
	cur, err := d.Store.GetGatewayTicket(ctx, t.TicketID)
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	if err != nil || !validGrant(cur, t.GatewayID, now().UnixMilli(), false) || !fresh.matches(cur) || t.Grant["sessionId"] != cur.Grant["sessionId"] {
		return nil, errGrant
	}
	out, err := fresh.Post(ctx, p.asAgent, p.message, p.props)
	if err != nil || !mmIDRe.MatchString(field(out, "id")) || out["channel_id"] != fresh.ChannelID || out["root_id"] != fresh.ThreadRootPostID || out["user_id"] != p.author(fresh) {
		return nil, errFailed
	}
	return fields{"postId": out["id"], "channelId": fresh.ChannelID, "threadRootPostId": fresh.ThreadRootPostID, "userId": out["user_id"]}, nil
}
func requestDigest(data ...any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(data)
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return hex.EncodeToString(sum[:])
}
func prepareVoicePost(op string, b fields, caller string) *voicePost {
	if op == "turn" {
		id, msg := field(b, "turnId"), field(b, "text")
		if !turnIDRe.MatchString(id) || strings.TrimSpace(msg) == "" || len(utf16.Encode([]rune(msg))) > 8000 {
			return nil
		}
		props := fields{"octogee": fields{"kind": "voice-turn", "turnId": id}}
		if _, ok := b["ingressToken"]; ok {
			if !ingressRe.MatchString(field(b, "ingressToken")) {
				return nil
			}
			props["openclaw_consult_ingress"] = b["ingressToken"]
		}
		msg = "🎙 " + strings.TrimSpace(msg)
		return &voicePost{id, requestDigest(msg, b["ingressToken"]), msg, false, props}
	}
	entries, _ := b["entries"].([]any)
	truncated, ok := b["truncated"].(bool)
	if !ok || len(entries) == 0 || len(entries) > 128 {
		return nil
	}
	lines := []string{"Voice call record", "Participant: " + caller, "Received finalized speech before close; not proof of playback or later task completion.", ""}
	seen := map[string]bool{}
	total := 0
	var data [][]string
	for _, raw := range entries {
		e, _ := raw.(fields)
		id, role, text := field(e, "transcriptId"), field(e, "role"), field(e, "text")
		n := len(utf16.Encode([]rune(text)))
		total += n
		if len(e) != 3 || !transcriptIDRe.MatchString(id) || seen[id] || role != "user" && role != "assistant" || strings.TrimSpace(text) == "" || n > 2000 || total > 12000 {
			return nil
		}
		seen[id] = true
		data = append(data, []string{id, role, text})
		label := "Coach"
		if role == "user" {
			label = "Participant"
		}
		lines = append(lines, label+": "+strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "@", "＠"))
	}
	if truncated {
		lines = append(lines, "[Record truncated.]")
	}
	props := fields{"octogee": fields{"kind": "voice-archive", "sessionId": b["sessionId"], "participantMmUserId": caller, "truncated": truncated}}
	return &voicePost{"archive", requestDigest(data, truncated), strings.Join(lines, "\n"), true, props}
}
