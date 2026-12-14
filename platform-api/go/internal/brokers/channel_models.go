package brokers

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	modelProvider = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,127}$")
	providerLine  = regexp.MustCompile(`^- ([a-z0-9][a-z0-9._-]{0,127}) \([0-9]+\)$`)
	currentLine   = regexp.MustCompile(`(?im)^(?:🧠\s*)?Model(?::| set to| reset to default \()\s*([^\s·)]+)`)
	rejectedLine  = regexp.MustCompile(`(?i)\b(?:not allowed|unknown provider|unavailable|missing auth|authentication|error)\b`)
	appliedLine   = regexp.MustCompile(`(?i)^Model (?:set to|reset to default)`)
)

func modelCommand(b record) string {
	if !safeAgentIDRe.MatchString(strField(b, "agentId")) {
		return ""
	}
	if len(b) == 2 {
		switch b["operation"] {
		case "getSessionModel":
			return "/status"
		case "listModels":
			return "/models"
		case "resetSessionModel":
			return "/model default"
		}
	}
	if len(b) == 3 {
		switch b["operation"] {
		case "listModelsByProvider":
			if p := strField(b, "provider"); modelProvider.MatchString(p) {
				return "/models " + p
			}
		case "setSessionModel":
			if ref := strField(b, "modelRef"); validModel(ref) {
				return "/model " + ref
			}
		}
	}
	return ""
}

func parseModelReply(op, text string) record {
	result := record{"outcome": "unknown", "nativeMessage": text}
	if rejectedLine.MatchString(text) {
		result["outcome"] = "rejected"
	} else if (op == "setSessionModel" || op == "resetSessionModel") && appliedLine.MatchString(strings.TrimSpace(text)) {
		result["outcome"] = "applied"
	}
	if m := currentLine.FindStringSubmatch(text); m != nil && validModel(m[1]) {
		result["currentModel"] = m[1]
	}
	var models, providers []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if m := providerLine.FindStringSubmatch(line); m != nil && !slices.Contains(providers, m[1]) {
			providers = append(providers, m[1])
		}
		if model, ok := strings.CutPrefix(line, "- "); ok && validModel(model) && !slices.Contains(models, model) {
			models = append(models, model)
		}
	}
	if len(models) > 0 {
		result["models"] = models
	}
	if len(providers) > 0 {
		result["providers"] = providers
	}
	return result
}
func (p ModelPicker) channelModel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	actor, _ := middleware.AuthUserFromContext(ctx)
	ch := r.PathValue("channelId")
	if !mmPostIDRe.MatchString(ch) {
		server.WriteError(w, 400, "Invalid channel ID")
		return
	}
	var body record
	var command string
	if r.Method == "POST" {
		body, _ = server.ReadJSONMap(r)
		command = modelCommand(body)
		if command == "" {
			server.WriteError(w, 400, "Invalid model operation")
			return
		}
	}
	c, err := p.Runtime.conversation(ctx, actor.UID, ch, "")
	if err == errMissing {
		server.WriteError(w, 404, "Channel model controls unavailable")
		return
	}
	if err == errBinding {
		server.WriteError(w, 403, "Channel access denied")
		return
	}
	if err != nil {
		server.WriteError(w, 502, "Chat model control unavailable")
		return
	}
	owner := strField(c.scope, "ownerUid")
	db := p.Runtime.DB
	if r.Method == "GET" {
		selections, err := db.Users.SnapshotAgentModels(ctx, owner)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		result := record{"channelId": ch, "agentId": c.agent, "workspaceSlug": c.lane.slug, "defaultModel": selections[c.agent]}
		if c.lane.pid != "" {
			result["projectId"] = c.lane.pid
		}
		server.WriteJSON(w, 200, result)
		return
	}
	if body["agentId"] != c.agent {
		server.WriteError(w, 409, "The channel Agent changed; refresh settings")
		return
	}
	op := strField(body, "operation")
	if op == "setSessionModel" || op == "resetSessionModel" {
		user, err := p.Runtime.Store.GetUser(ctx, owner)
		if err != nil || user == nil {
			server.WriteError(w, 503, "Model access is unavailable.")
			return
		}
		access, _, _, err := p.policy(ctx, user)
		if err != nil {
			server.WriteError(w, 503, "Model access is unavailable.")
			return
		}
		if access != "catalog" {
			server.WriteError(w, 402, "Model selection is locked on the Free allowance.")
			return
		}
	}
	audit := server.NewTicketID()
	table := pgx.Identifier{db.Schema(), "session_model_audit"}.Sanitize()
	_, err = db.Pool().Exec(ctx, `INSERT INTO `+table+`(audit_id,actor_uid,channel_id,workspace_slug,project_id,agent_id,operation,requested_model,outcome,created_at) VALUES($1,$2,$3,$4,NULLIF($5::text,''),$6,$7,$8,'pending',$9)`, audit, actor.UID, ch, c.lane.slug, c.lane.pid, c.agent, op, body["modelRef"], time.Now().UnixMilli())
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	out, err := p.dispatchModel(ctx, c, ch, op, command)
	if err != nil {
		out = record{"outcome": "failed"}
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, writeErr := db.Pool().Exec(finish, `UPDATE `+table+` SET outcome=$2,command_post_id=$3,reply_post_id=$4,resulting_model=$5,completed_at=$6 WHERE audit_id=$1`, audit, out["outcome"], out["commandPostId"], out["replyPostId"], out["currentModel"], time.Now().UnixMilli())
	if err != nil {
		server.WriteError(w, 502, "Chat model control unavailable")
		return
	}
	if writeErr != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	server.WriteJSON(w, 200, out)
}
func (p ModelPicker) dispatchModel(ctx context.Context, c *conversation, ch, op, command string) (record, error) {
	var posted record
	if err := p.Runtime.mmCall(ctx, c.token, "posts", record{"channel_id": ch, "message": command}, &posted); err != nil {
		return nil, err
	}
	id := strField(posted, "id")
	sent := positiveTime(posted["create_at"])
	if !mmPostIDRe.MatchString(id) || posted["channel_id"] != ch || posted["user_id"] != c.caller || sent <= 0 {
		return nil, errBinding
	}
	for i := 0; i < 20; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		var thread struct{ Posts map[string]record }
		if err := p.Runtime.mmRead(ctx, c.token, "posts/"+id+"/thread", &thread); err != nil {
			return nil, err
		}
		var first record
		for _, r := range thread.Posts {
			if r["channel_id"] == ch && r["user_id"] == c.coach && r["id"] != id && mmPostIDRe.MatchString(strField(r, "id")) && r["root_id"] == id && positiveTime(r["create_at"]) >= sent && (first == nil || positiveTime(r["create_at"]) < positiveTime(first["create_at"])) {
				first = r
			}
		}
		if first != nil {
			text := []rune(strField(first, "message"))
			text = text[:min(len(text), 8192)]
			out := parseModelReply(op, string(text))
			out["commandPostId"] = id
			out["replyPostId"] = first["id"]
			return out, nil
		}
	}
	return record{"outcome": "unknown", "nativeMessage": "No correlated Agent reply was received.", "commandPostId": id}, nil
}
