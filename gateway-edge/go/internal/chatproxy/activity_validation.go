package chatproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	started       = "turn.started"
	completed     = "item.completed"
	committed     = "answer.committed"
	finalized     = "turn.finalized"
	rootItem      = "octogee:run-root"
	answerItem    = "octogee:answer-commit"
	finalizedItem = "octogee:turn-finalized"
)

type activityProblem struct {
	status int
	code   string
}

func (p activityProblem) Error() string { return p.code }
func invalid(code string) error         { return activityProblem{422, code} }

var (
	integrity       = activityProblem{503, "activity_integrity_failure"}
	unavailable     = activityProblem{503, "activity_unavailable"}
	denied          = activityProblem{403, "binding_mismatch"}
	conflict        = activityProblem{409, "payload_conflict"}
	attachmentMedia = regexp.MustCompile("^(text/[a-z0-9][a-z0-9.+-]{0,63}|application/(json|x-ndjson|xml))$")
	safeFilename    = regexp.MustCompile("^[^/\\\\[:cntrl:]]{1,255}$")
)

func object(m fields, k string) fields { v, _ := m[k].(fields); return v }
func has(m fields, k string) bool      { _, ok := m[k]; return ok }
func only(m fields, keys string) bool {
	if m == nil {
		return false
	}
	allowed := strings.Fields(keys)
	for k := range m {
		if !slices.Contains(allowed, k) {
			return false
		}
	}
	return true
}
func oneOf(v any, values string) bool {
	str, _ := v.(string)
	return slices.Contains(strings.Fields(values), str)
}
func required(m fields, keys string) bool {
	for _, k := range strings.Fields(keys) {
		v := field(m, k)
		if v == "" {
			return false
		}
	}
	return true
}
func optional(m fields, keys string) bool {
	for _, k := range strings.Fields(keys) {
		if has(m, k) && !required(m, k) {
			return false
		}
	}
	return true
}
func num(m fields, k string) int64 {
	n, ok := m[k].(float64)
	if !ok || n < 0 || math.Trunc(n) != n || n > 9007199254740991 {
		return -1
	}
	return int64(n)
}
func digest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
func eventKey(r fields, item string, version int64) string {
	return digest([]byte(fmt.Sprintf("v1\n%s\n%s\n%s\n%d", field(r, "conversationId"), field(r, "runId"), item, version)))
}
func canonical(value any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if !bytes.Contains(raw, []byte("\\u202")) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			if i+6 <= len(raw) && string(raw[i+1:i+5]) == "u202" && (raw[i+5] == '8' || raw[i+5] == '9') {
				out = append(out, 0xe2, 0x80, 0xa8+raw[i+5]-'8')
				i += 5
				continue
			}
			out = append(out, raw[i])
			i++
		}
		out = append(out, raw[i])
	}
	return out
}
func validAnswer(a fields) bool {
	if !only(a, "terminalOutcome deliveryOutcome postIds parts") || !oneOf(a["terminalOutcome"], "completed failed stopped") || !oneOf(a["deliveryOutcome"], "delivered partial failed suppressed not-attempted") {
		return false
	}
	posts, ok := a["postIds"].([]any)
	parts, valid := a["parts"].([]any)
	if !ok || !valid || len(posts) != len(parts) || (len(parts) > 0) != oneOf(a["deliveryOutcome"], "delivered partial") {
		return false
	}
	seen := map[string]bool{}
	for i, v := range parts {
		p, _ := v.(fields)
		id := field(p, "postId")
		if !only(p, "postId kind index rootPostId threadId") || num(p, "index") != int64(i) || !oneOf(p["kind"], "text media voice poll card preview unknown") || !optional(p, "rootPostId threadId") || !nativeID.MatchString(id) || seen[id] || id != posts[i] {
			return false
		}
		seen[id] = true
	}
	return true
}
func validateItem(r, item fields) error {
	if !only(item, "kind status summary detail attachment") || !required(item, "summary") || !oneOf(item["kind"], "commentary tool plan patch checkpoint compaction fallback approval error") || !oneOf(item["status"], "completed failed waiting") {
		return invalid("invalid_item")
	}
	id := field(r, "itemId")
	const approval = "octogee:approval:"
	if strings.HasPrefix(id, approval) != (item["kind"] == "approval") || id == approval || item["kind"] == "approval" && num(r, "semanticVersion") != 1 {
		return invalid("invalid_approval")
	}
	if id == "octogee:terminal-error" {
		if item["kind"] != "error" || item["status"] != "failed" || num(r, "semanticVersion") != 1 {
			return invalid("invalid_terminal_error")
		}
	} else if strings.HasPrefix(id, "octogee:") && !strings.HasPrefix(id, approval) {
		return invalid("unknown_reserved_item")
	}
	if has(item, "detail") {
		if has(item, "attachment") {
			return invalid("duplicate_detail")
		}
		detail := object(item, "detail")
		if !only(detail, "format text") || !oneOf(detail["format"], "text markdown json") || !required(detail, "text") {
			return invalid("invalid_detail")
		}
		if len(field(detail, "text")) > 48<<10 {
			return activityProblem{413, "inline_detail_too_large"}
		}
	}
	if has(item, "attachment") {
		a := object(item, "attachment")
		filename := field(a, "filename")
		if !only(a, "filename mediaType byteLength sha256 multipartField") || !required(a, "filename mediaType sha256") || !safeFilename.MatchString(filename) || strings.TrimSpace(filename) != filename || len(filename) > 255 || filename == "." || filename == ".." || !attachmentMedia.MatchString(field(a, "mediaType")) || num(a, "byteLength") < 1 || a["multipartField"] != "detail" {
			return invalid("invalid_attachment")
		}
	}
	return nil
}
func validateActivity(e fields) error {
	const common = "schemaVersion eventKey emittedAt ref redaction type"
	if num(e, "schemaVersion") != 1 {
		return invalid("invalid_schema_version")
	}
	if _, err := time.Parse(time.RFC3339Nano, field(e, "emittedAt")); err != nil {
		return invalid("invalid_emitted_at")
	}
	redaction := object(e, "redaction")
	if len(redaction) != 2 || redaction["policy"] != "octogee-v1" || redaction["appliedAt"] != "producer" {
		return invalid("invalid_redaction")
	}
	r := object(e, "ref")
	const mandatory = "conversationId turnId runId agentId sessionKey origin mainChannelId mainRootPostId itemId"
	const extras = "parentRunId retryOfRunId requesterSessionKey inputPostId"
	if !only(r, mandatory+" "+extras+" ordinal semanticVersion") || !required(r, mandatory) || !optional(r, extras) || !oneOf(r["origin"], "human retry followup subagent scheduled") || num(r, "ordinal") < 0 || num(r, "semanticVersion") < 1 {
		return invalid("invalid_ref")
	}
	if r["conversationId"] != r["mainChannelId"] {
		return invalid("conversation_channel_mismatch")
	}
	v := num(r, "semanticVersion")
	switch field(e, "type") {
	case started:
		if !only(e, common) || r["itemId"] != rootItem || num(r, "ordinal") != 0 || v != 1 {
			return invalid("invalid_run_root")
		}
	case finalized:
		if !only(e, common+" outcome") || !oneOf(e["outcome"], "completed failed stopped") || r["itemId"] != finalizedItem || v != 1 {
			return invalid("invalid_finalization")
		}
	case committed:
		if !only(e, common+" answer") || !validAnswer(object(e, "answer")) || r["itemId"] != answerItem || v != 1 {
			return invalid("invalid_answer_commit")
		}
	case completed:
		if !only(e, common+" item") {
			return invalid("invalid_envelope")
		}
		if err := validateItem(r, object(e, "item")); err != nil {
			return err
		}
	default:
		return invalid("invalid_event_type")
	}
	if e["eventKey"] != eventKey(r, field(r, "itemId"), v) {
		return invalid("event_key_mismatch")
	}
	return nil
}
