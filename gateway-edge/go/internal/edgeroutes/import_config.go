package edgeroutes

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

type importMap = map[string]any

func importObj(v any) importMap          { m, _ := v.(importMap); return m }
func importStr(v any) string             { s, _ := v.(string); return s }
func importArray(v any) []any            { a, _ := v.([]any); return a }
func importError(code, msg string) error { return &AgentImportError{Code: code, Message: msg} }
func importInvalid(msg string) error     { return importError("invalid_config_artifact", msg) }
func importUnsafe(msg string) error      { return importError("unsafe_config_artifact", msg) }
func importOnly(m importMap, keys ...string) bool {
	for key := range m {
		if !slices.Contains(keys, key) {
			return false
		}
	}
	return true
}
func importLen(s string) int { return len(utf16.Encode([]rune(s))) }
func importText(m importMap, key string, v any, max int) {
	if s := strings.TrimSpace(importStr(v)); s != "" && importLen(s) <= max {
		m[key] = s
	}
}
func importSub(m importMap, key string, v importMap) {
	if len(v) > 0 {
		m[key] = v
	}
}
func importOneOf(v any, values ...string) bool { return slices.Contains(values, importStr(v)) }

var (
	importCredentialName = regexp.MustCompile(`(?:token|secret|password|passwd|credentials?|cookie|authorization|authheader|oauth|bearer|auth|apikey|privatekey|accesskey|signingkey|encryptionkey|clientkey|webhookkey)$`)
	importSensitiveText  = regexp.MustCompile(`\b(?:sk-[\w-]{20,}|gh[pousr]_[A-Za-z\d]{30,}|github_pat_\w{20,}|xox[baprs]-[\w-]{20,}|AKIA[\dA-Z]{16}\b|AIza[\w-]{30,})`)
	importLongText       = regexp.MustCompile(`[\w+/=-]{40,}`)
	importSensitiveDir   = regexp.MustCompile(`^(?:credentials?|secrets?|sessions?|auth[-_]?profiles?)$`)
	importBadLeaf        = regexp.MustCompile(`^openclaw\.json(?:[._-].+|~)?$|(^|[._-])(id_rsa|id_ed25519|private[-_.]?key)([._-]|$)`)
	importRootSecret     = regexp.MustCompile(`^(credentials?|secrets?)([._-].*)?$`)
)

func allowedImportWorkspacePath(rel string) bool {
	if rel == "" || !utf8.ValidString(rel) || len(rel) > 8192 || importLen(rel) > 2048 || strings.ContainsAny(rel, "\\") || strings.IndexFunc(rel, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return false
	}
	parts := strings.Split(strings.ToLower(rel), "/")
	for i, s := range parts {
		if importOneOf(s, "", ".", "..", ".git", ".ssh", ".openclaw", ".aws", ".azure", ".kube", ".docker", ".env") || strings.HasPrefix(s, ".env.") || importSensitiveDir.MatchString(s) || i > 0 && parts[i-1] == ".config" && s == "gcloud" {
			return false
		}
	}
	leaf := parts[len(parts)-1]
	if len(parts) == 1 && (leaf == "openclaw-workspace-state.json" || importRootSecret.MatchString(leaf)) {
		return false
	}
	return !importOneOf(leaf, ".npmrc", ".pypirc", ".netrc", ".git-credentials", "application_default_credentials.json") && !importBadLeaf.MatchString(leaf)
}

func importSensitive(s string) bool {
	if importSensitiveText.MatchString(s) {
		return true
	}
	for _, word := range importLongText.FindAllString(s, -1) {
		var counts [128]int
		var lower, upper, digit bool
		for i := 0; i < len(word); i++ {
			c := word[i]
			counts[c]++
			lower = lower || c >= 'a' && c <= 'z'
			upper = upper || c >= 'A' && c <= 'Z'
			digit = digit || c >= '0' && c <= '9'
		}
		if !lower || !upper || !digit {
			continue
		}
		var entropy float64
		for _, n := range counts {
			if n > 0 {
				p := float64(n) / float64(len(word))
				entropy -= p * math.Log2(p)
			}
		}
		if entropy >= 4.5 {
			return true
		}
	}
	return false
}

func importBlockedKey(k string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(k), "-", "")
	flat := strings.ReplaceAll(normalized, "_", "")
	at, dot := strings.Index(k, "@"), strings.LastIndex(k, ".")
	email := at > 0 && at == strings.LastIndex(k, "@") && dot > at+1 && dot < len(k)-1 && strings.IndexFunc(k, unicode.IsSpace) < 0
	return email || importSensitive(k) || importCredentialName.MatchString(flat) || importOneOf(flat, "key", "passphrase", "sharedkey") ||
		importOneOf(normalized, "__proto__", "constructor", "prototype", "agentdir", "workspace", "workspacedir", "statepath", "homedir", "bindings", "channels", "cron", "discovery", "env", "gateway", "hooks", "logging", "nodes", "plugins", "sessions", "tools")
}

// Doctor only receives the selected agent and its defaults. Keep a single
// budget across both, matching the portable artifact builder.
func filterImportDoctor(v any, depth int, left *int) (any, bool) {
	if depth > 20 || *left <= 0 {
		return nil, false
	}
	*left--
	switch x := v.(type) {
	case importMap:
		out := importMap{}
		for k, value := range x {
			if importBlockedKey(k) {
				continue
			}
			if y, ok := filterImportDoctor(value, depth+1, left); ok {
				out[k] = y
			}
		}
		return out, true
	case []any:
		out := []any{}
		for _, value := range x {
			if y, ok := filterImportDoctor(value, depth+1, left); ok {
				out = append(out, y)
			}
		}
		return out, true
	case string:
		return x, !importSensitive(x)
	default:
		return x, true
	}
}

var importRuntimeFields = []string{"bootstrapMaxChars", "bootstrapTotalMaxChars", "thinkingDefault", "verboseDefault", "timeoutSeconds"}

func importPortable(candidate, agent importMap) importMap {
	defaults := importObj(importObj(candidate["agents"])["defaults"])
	value := func(k string) any {
		if agent[k] != nil {
			return agent[k]
		}
		return defaults[k]
	}
	out := importMap{}
	importText(out, "sourceAgentId", agent["id"], 160)
	importText(out, "sourceOpenClawVersion", importObj(candidate["meta"])["lastTouchedVersion"], 100)
	importText(out, "name", agent["name"], 80)
	importText(out, "persona", agent["persona"], 4000)
	identity, raw := importMap{}, importObj(agent["identity"])
	importText(identity, "name", raw["name"], 80)
	importText(identity, "emoji", raw["emoji"], 32)
	importSub(out, "identity", identity)
	h := importMap{}
	for _, src := range []importMap{defaults, agent} {
		for k, v := range importObj(src["heartbeat"]) {
			h[k] = v
		}
	}
	hb := importMap{}
	importText(hb, "every", h["every"], 40)
	if a := importObj(h["activeHours"]); importOnly(a, "start", "end", "timezone") {
		hours := importMap{}
		for _, k := range []string{"start", "end"} {
			importText(hours, k, a[k], 20)
		}
		importText(hours, "timezone", a["timezone"], 100)
		importSub(hb, "activeHours", hours)
	}
	if light, ok := h["lightContext"].(bool); ok {
		hb["lightContext"] = light
	}
	importSub(out, "heartbeat", hb)
	for k, max := range map[string]int64{"bootstrapMaxChars": 200000, "bootstrapTotalMaxChars": 500000, "timeoutSeconds": 3600} {
		if n, ok := jsonInt(value(k), 1, max); ok {
			out[k] = n
		}
	}
	for _, k := range []string{"thinkingDefault", "verboseDefault"} {
		importText(out, k, value(k), 40)
	}
	model := importMap{}
	key := value("model")
	if src := importObj(key); src != nil {
		importText(model, "primary", src["primary"], 240)
		var fallbacks []any
		for _, raw := range importArray(src["fallbacks"]) {
			s := strings.TrimSpace(importStr(raw))
			if s != "" && importLen(s) <= 240 {
				fallbacks = append(fallbacks, s)
			}
			if len(fallbacks) == 20 {
				break
			}
		}
		if len(fallbacks) > 0 {
			model["fallbacks"] = fallbacks
		}
	} else {
		importText(model, "primary", key, 240)
	}
	importSub(out, "requestedModel", model)
	return out
}

func importCandidate(config importMap, id string) (candidate, portable importMap) {
	agents := importObj(config["agents"])
	var selected importMap
	_, keyed := agents["entries"]
	if keyed {
		if _, exists := agents["list"]; exists || importBlockedKey(id) {
			return nil, nil
		}
		selected = importObj(importObj(agents["entries"])[id])
		if _, ok := selected["id"]; ok {
			return nil, nil
		}
	} else {
		for _, item := range importArray(agents["list"]) {
			m := importObj(item)
			if m["id"] == id {
				if selected != nil {
					return nil, nil
				}
				selected = m
			}
		}
	}
	if selected == nil {
		return nil, nil
	}
	budget := 5000
	clean, _ := filterImportDoctor(selected, 0, &budget)
	safe := importObj(clean)
	if safe == nil {
		return nil, nil
	}
	next := importMap{}
	if raw := importObj(agents["defaults"]); raw != nil {
		d, _ := filterImportDoctor(raw, 0, &budget)
		importSub(next, "defaults", importObj(d))
	}
	if keyed {
		next["entries"] = importMap{id: safe}
	} else {
		next["list"] = []any{safe}
	}
	candidate = importMap{"agents": next}
	meta := importMap{}
	importText(meta, "lastTouchedVersion", importObj(config["meta"])["lastTouchedVersion"], 100)
	importSub(candidate, "meta", meta)
	entry := importMap{"id": id}
	for k, v := range safe {
		entry[k] = v
	}
	return candidate, importPortable(candidate, entry)
}

func sameImportJSON(a, b any) bool {
	rawA, err := json.Marshal(a)
	rawB, errB := json.Marshal(b)
	return err == nil && errB == nil && string(rawA) == string(rawB)
}

func validateImportArtifacts(a importMap) error {
	if _, ok := jsonInt(a["formatVersion"], 1, 1); !ok || !importOnly(a, "formatVersion", "portableAgent", "configInventory", "doctorCandidate") {
		return importInvalid("unsupported config artifact format")
	}
	inv, ok := a["configInventory"].([]any)
	if !ok || len(inv) > 500 {
		return importInvalid("configInventory must be a bounded array")
	}
	for _, raw := range inv {
		item := importObj(raw)
		path, pok := item["path"].(string)
		_, sok := item["sourceAgent"].(bool)
		if !pok || importLen(path) > 512 || !sok || !importOnly(item, "path", "valueType", "classification", "sourceAgent") || !importOneOf(item["valueType"], "array", "boolean", "null", "number", "object", "string") || !importOneOf(item["classification"], "credential", "host", "customer", "platform", "unknown") {
			return importInvalid("inventory entry is invalid")
		}
		if strings.Contains(path, "@") || importSensitive(path) {
			return importUnsafe("inventory path contains credential-like data")
		}
		for _, segment := range strings.FieldsFunc(path, func(r rune) bool { return r == '[' || r == ']' || r == '.' }) {
			if importSensitive(segment) {
				return importUnsafe("inventory path contains credential-like data")
			}
		}
	}
	portable := importObj(a["portableAgent"])
	id := importStr(portable["sourceAgentId"])
	if id == "" || strings.TrimSpace(id) != id || importLen(id) > 160 {
		return importInvalid("sourceAgentId is required")
	}
	candidate, expected := importCandidate(importObj(a["doctorCandidate"]), id)
	if candidate == nil {
		return importInvalid("doctorCandidate must contain the selected agent")
	}
	if !sameImportJSON(candidate, a["doctorCandidate"]) || !sameImportJSON(expected, portable) || importSensitive(id) {
		return importUnsafe("doctorCandidate is not a canonical match for the portable agent")
	}
	return nil
}
