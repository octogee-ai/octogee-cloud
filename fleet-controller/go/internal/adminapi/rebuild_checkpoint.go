package adminapi

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

var workspaceRepo = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,127}$")
var configRevisionPattern = regexp.MustCompile("^[0-9a-f]{40,64}$")
var workspaceCommit = regexp.MustCompile("^[0-9a-f]{40}$")
var automationKey = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,39}$")
var automationChannel = regexp.MustCompile("^[a-z0-9]{26}$")

func rebuildMap(v any) map[string]any { m, _ := v.(map[string]any); return m }
func rebuildDigest(v any) string {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	b := bytes.TrimSuffix(out.Bytes(), []byte{'\n'})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func validWorkspace(commits map[string]any) bool {
	if commits["workspace"] == nil {
		return false
	}
	for k, v := range commits {
		if !workspaceRepo.MatchString(k) || !workspaceCommit.MatchString(asString(v)) {
			return false
		}
	}
	return true
}
func automationMatches(actual, expected any) bool {
	if obj := rebuildMap(expected); obj != nil {
		row := rebuildMap(actual)
		for key, v := range obj {
			if !automationMatches(row[key], v) {
				return false
			}
		}
		return true
	}
	return rebuildDigest(actual) == rebuildDigest(expected)
}
func boundedAutomationText(text string, n int) bool {
	return strings.TrimSpace(text) != "" && len(utf16.Encode([]rune(text))) <= n
}
func restoreDeclaration(job map[string]any, slug, channel, sender string) map[string]any {
	agent := "octogee-" + slug + "-coach"
	enabled, ok := job["enabled"].(bool)
	if !ok || job["agentId"] != agent || !automationChannel.MatchString(channel) {
		return nil
	}
	account := slug + "-coach"
	delivery := map[string]any{"mode": "announce", "channel": "mattermost", "accountId": account, "to": "channel:" + channel}
	if job["declarationKey"] == "octogee:coach-monitor:"+agent {
		return map[string]any{"declarationKey": job["declarationKey"], "name": "Proactive check (" + agent + ")", "agentId": agent, "enabled": enabled, "schedule": map[string]any{"kind": "every", "everyMs": 1800000}, "sessionTarget": "session:agent:" + agent + ":main", "sessionKey": "agent:" + agent + ":main", "wakeMode": "now", "idleOnly": true, "payload": map[string]any{"kind": "agentTurn", "message": "Review your automation scratch checklist and relevant session context. Do not infer or repeat old tasks from prior conversations. Take useful action only when needed. Use NO_REPLY when there is nothing to tell the user.", "skipIfScratchEmpty": true}, "delivery": delivery}
	}
	key, ok := strings.CutPrefix(asString(job["declarationKey"]), "octogee:owner-automation:"+agent+":")
	if sender == "" || !ok || !automationKey.MatchString(key) {
		return nil
	}
	name := asString(job["displayName"])
	if job["displayName"] == nil {
		name = asString(job["name"])
	}
	prompt := asString(rebuildMap(job["payload"])["message"])
	schedule := rebuildMap(job["schedule"])
	expr, exprOK := schedule["expr"].(string)
	tz, tzOK := schedule["tz"].(string)
	if !boundedAutomationText(name, 100) || !boundedAutomationText(prompt, 4000) || !exprOK || !tzOK {
		return nil
	}
	session := "agent:" + agent + ":mattermost:group:" + channel
	expected := map[string]any{"agentId": agent, "sessionTarget": "isolated", "owner": map[string]any{"agentId": agent, "sessionKey": session, "accountId": account},
		"schedule": map[string]any{"kind": "cron", "expr": expr, "tz": tz}, "payload": map[string]any{"kind": "agentTurn", "message": prompt, "toolsAllow": []string{"octogee_google_calendar_events", "octogee_google_gmail_search", "octogee_google_gmail_get", "octogee_google_tasks_lists", "octogee_google_tasks_list"}},
		"delivery": delivery, "scheduledToolPolicy": map[string]any{"version": 1, "mode": "account", "ownerSessionKey": session, "ownerAccountId": account},
		"toolsAllowProvenance": map[string]any{"version": 1, "source": "authenticated-requester", "callerOrigin": map[string]any{"kind": "external", "channel": "mattermost"}, "channelRequester": map[string]any{"version": 1, "channel": "mattermost", "accountId": account, "senderId": sender}}}
	if !automationMatches(job, expected) {
		return nil
	}
	expected["displayName"], expected["name"], expected["declarationKey"], expected["enabled"], expected["wakeMode"] = name, key, job["declarationKey"], enabled, "now"
	return expected
}

type RebuildPlan struct {
	Revision     string
	Commits      map[string]any
	Snapshot     map[string]any
	ScheduleHash string
	Held         []map[string]any
	Declarations []map[string]any
	Scratch      []map[string]any
	Retained     []map[string]any
}

func (p RebuildPlan) HeldIDs() []string {
	out := make([]string, 0, len(p.Held))
	for _, row := range p.Held {
		out = append(out, asString(row["id"]))
	}
	return out
}
func stringSlice(raw any) ([]string, bool) {
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, v := range items {
		s := asString(v)
		if s == "" {
			return nil, false
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out, true
}
func (p *RebuildPlan) parseSchedule(slug, channel, sender string) bool {
	s := p.Snapshot
	v, _ := parseJSONNumberInt64(s["version"])
	ids, idOK := stringSlice(s["agentIds"])
	jobs, jobOK := s["jobs"].([]any)
	scratch, scratchOK := s["scratch"].([]any)
	if v != 1 || asString(s["operationId"]) == "" || !idOK || len(ids) == 0 || !jobOK || !scratchOK {
		return false
	}
	for _, id := range ids {
		if !migration.AgentForSlug(id, slug) {
			return false
		}
	}
	retained := []string{}
	if raw, present := s["retainedJobIds"]; present {
		var ok bool
		retained, ok = stringSlice(raw)
		if !ok {
			return false
		}
	}
	held := map[string]string{}
	for _, id := range retained {
		held[id] = "Saved in the source checkpoint for review."
	}
	seen := map[string]bool{}
	authorized := map[string]map[string]any{}
	normalized := make([]map[string]any, 0, len(jobs))
	for _, v := range jobs {
		job := rebuildMap(v)
		id := asString(job["id"])
		if id == "" || seen[id] || !slices.Contains(ids, asString(job["agentId"])) {
			return false
		}
		seen[id] = true
		normalized = append(normalized, job)
		if def := restoreDeclaration(job, slug, channel, sender); def != nil {
			authorized[id] = def
			continue
		}
		held[id] = "Saved in the source checkpoint. Restore requires the original scheduler requester."
		name := asString(job["name"])
		if name == "" {
			name = id
		}
		p.Retained = append(p.Retained, map[string]any{"name": name, "agentId": job["agentId"], "sourceJobId": id, "error": held[id]})
	}
	clean := make([]map[string]any, 0, len(scratch))
	byJob := map[string]any{}
	for _, v := range scratch {
		row := rebuildMap(v)
		id := asString(row["jobId"])
		if !seen[id] {
			return false
		}
		for _, key := range []string{"content", "sourceSha256"} {
			field, has := row[key]
			_, ok := field.(string)
			if !has || field != nil && !ok {
				return false
			}
		}
		for _, key := range []string{"revision", "updatedAtMs"} {
			n, ok := parseJSONNumberInt64(row[key])
			if !ok || n < -9007199254740991 || n > 9007199254740991 {
				return false
			}
		}
		stable := maps.Clone(row)
		delete(stable, "updatedAtMs")
		clean = append(clean, stable)
		if authorized[id] != nil {
			p.Scratch = append(p.Scratch, row)
			byJob[id] = row["content"]
		}
	}
	for _, row := range normalized {
		id := asString(row["id"])
		if def := authorized[id]; def != nil {
			p.Declarations = append(p.Declarations, map[string]any{"sourceJobId": id, "agentId": row["agentId"], "job": def, "scratch": byJob[id]})
		}
	}
	p.Held = make([]map[string]any, 0, len(held))
	for _, id := range slices.Sorted(maps.Keys(held)) {
		p.Held = append(p.Held, map[string]any{"id": id, "reason": held[id]})
	}
	slices.SortStableFunc(clean, func(a, b map[string]any) int { return cmp.Compare(asString(a["jobId"]), asString(b["jobId"])) })
	slices.SortFunc(normalized, func(a, b map[string]any) int { return cmp.Compare(asString(a["id"]), asString(b["id"])) })
	p.ScheduleHash = rebuildDigest(map[string]any{"version": 1, "agentIds": ids, "jobs": normalized, "scratch": clean, "retainedJobIds": retained})
	return p.ScheduleHash != ""
}

func (p *RebuildPlan) Approved(input map[string]any) bool {
	return p.Revision == input["configRevision"] && rebuildDigest(p.Commits) == input["workspaceCheckpoint"] && p.ScheduleHash == input["scheduleCheckpoint"] && rebuildDigest(p.HeldIDs()) == rebuildDigest(input["heldScheduleIds"])
}
