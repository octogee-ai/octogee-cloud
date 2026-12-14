package edgeroutes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// The outer approval uses stable JSON. Its nested config digest is over
// JSON.stringify(validatedArtifacts), which preserves the source object
// order inside the inventory and the selected Doctor candidate.
func importJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

func orderedImportFields(m importMap, keys ...string) (json.RawMessage, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for _, key := range keys {
		v, ok := m[key]
		if !ok {
			continue
		}
		b, err := importJSON(v)
		if err != nil {
			return nil, err
		}
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, "%q:", key)
		buf.Write(b)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func rawImportMap(v any) (map[string]json.RawMessage, error) {
	b, err := importJSON(v)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	err = json.Unmarshal(b, &raw)
	return raw, err
}

func importWireArtifacts(body importMap, raw map[string]json.RawMessage) importMap {
	out := importMap{}
	for k, v := range body {
		out[k] = v
	}
	for _, k := range []string{"doctorCandidate", "configInventory"} {
		if b, ok := raw[k]; ok {
			out[k] = b
		}
	}
	return out
}

func readImportGithubBody(r *http.Request) (importMap, error) {
	var raw map[string]json.RawMessage
	if err := readJSONBody(r, 4<<20, &raw); err != nil {
		return nil, err
	}
	var m importMap
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if a := importObj(m["artifacts"]); a != nil {
		var pieces map[string]json.RawMessage
		if err = json.Unmarshal(raw["artifacts"], &pieces); err != nil {
			return nil, err
		}
		m["artifacts"] = importWireArtifacts(a, pieces)
	}
	return m, nil
}

func parseLocalImportMetadata(entries map[string][]byte) (manifest, artifacts importMap, err error) {
	invalid := func() (importMap, importMap, error) {
		return nil, nil, importError("invalid_archive_metadata", "archive metadata is missing or invalid")
	}
	if json.Unmarshal(entries["manifest.json"], &manifest) != nil || !importOnly(manifest, "formatVersion", "sourceAgentId", "hadGit", "uncommittedFileCount") {
		return invalid()
	}
	id := importStr(manifest["sourceAgentId"])
	_, version := jsonInt(manifest["formatVersion"], 1, 1)
	_, count := jsonInt(manifest["uncommittedFileCount"], 0, 1<<53-1)
	_, git := manifest["hadGit"].(bool)
	if !version || !count || !git || id == "" || importLen(id) > 160 {
		return invalid()
	}
	raw := map[string]json.RawMessage{"portableAgent": entries["portable-agent.json"], "configInventory": entries["config-inventory.json"], "doctorCandidate": entries["doctor-candidate.json"]}
	artifacts = importMap{"formatVersion": agentImportFormatVersion}
	for k, b := range raw {
		var v any
		if json.Unmarshal(b, &v) != nil {
			return invalid()
		}
		artifacts[k] = v
	}
	if err = validateImportArtifacts(artifacts); err != nil {
		return nil, nil, err
	}
	if importObj(artifacts["portableAgent"])["sourceAgentId"] != id {
		return invalid()
	}
	return manifest, importWireArtifacts(artifacts, raw), nil
}

func normalizedImportArtifacts(a importMap) (importMap, error) {
	b, err := json.Marshal(a)
	var decoded importMap
	if err != nil || json.Unmarshal(b, &decoded) != nil {
		return nil, importInvalid("invalid artifacts")
	}
	return decoded, validateImportArtifacts(decoded)
}

func importConfigBytes(a importMap) ([]byte, error) {
	normalized, err := normalizedImportArtifacts(a)
	if err != nil {
		return nil, err
	}
	portable := importObj(normalized["portableAgent"])
	heartbeat := importObj(portable["heartbeat"])
	for _, entry := range []struct {
		parent importMap
		key    string
		order  []string
	}{
		{portable, "identity", []string{"name", "emoji"}},
		{heartbeat, "activeHours", []string{"start", "end", "timezone"}},
		{portable, "heartbeat", []string{"every", "activeHours", "lightContext"}},
		{portable, "requestedModel", []string{"primary", "fallbacks"}},
	} {
		if child := importObj(entry.parent[entry.key]); child != nil {
			value, err := orderedImportFields(child, entry.order...)
			if err != nil {
				return nil, err
			}
			entry.parent[entry.key] = value
		}
	}
	p, err := orderedImportFields(portable, "sourceAgentId", "sourceOpenClawVersion", "name", "persona", "identity", "heartbeat", "bootstrapMaxChars", "bootstrapTotalMaxChars", "thinkingDefault", "verboseDefault", "timeoutSeconds", "requestedModel")
	if err != nil {
		return nil, err
	}
	candidate, err := rawImportMap(a["doctorCandidate"])
	if err != nil {
		return nil, err
	}
	agents, err := rawImportMap(candidate["agents"])
	if err != nil {
		return nil, err
	}
	fields := importMap{}
	for k, v := range agents {
		fields[k] = v
	}
	agentBytes, err := orderedImportFields(fields, "defaults", "entries", "list")
	if err != nil {
		return nil, err
	}
	cm := importMap{"agents": agentBytes}
	if meta, ok := candidate["meta"]; ok {
		cm["meta"] = meta
	}
	doctor, err := orderedImportFields(cm, "meta", "agents")
	if err != nil {
		return nil, err
	}
	encoded, err := orderedImportFields(importMap{"formatVersion": 1, "portableAgent": p, "configInventory": a["configInventory"], "doctorCandidate": doctor}, "formatVersion", "portableAgent", "configInventory", "doctorCandidate")
	if err != nil {
		return nil, err
	}
	return normalizeImportTokens(encoded)
}

func importApprovalHash(plan, inspection, comparison importMap) (string, error) {
	a, err := importConfigBytes(importObj(plan["artifacts"]))
	if err != nil {
		return "", err
	}
	config, err := importJSON(importMap{"source": importMap{"kind": "config"}, "destinationHead": "", "workspaceDigest": "", "configDigest": sha256Prefixed(a), "resolutions": importMap{}})
	if err != nil {
		return "", err
	}
	src := map[string]string{}
	for k, v := range importObj(plan["source"]) {
		src[k] = fmt.Sprint(v)
	}
	policy := importObj(plan["workspacePolicy"])
	payload, err := importJSON(importMap{"source": src, "destinationHead": plan["destinationHead"], "workspaceDigest": inspection["workspaceDigest"], "configDigest": sha256Prefixed(config), "resolutions": importMap{"workspaceConflictDigest": comparison["conflictDigest"], "preserveConvergedContextFiles": fmt.Sprint(policy["preserveConvergedContextFiles"])}})
	if err != nil {
		return "", err
	}
	return sha256Prefixed(payload), nil
}

func checkImportApproval(current, plan importMap, uid, approvalHash string, policy importMap) error {
	if approvalHash == "" || current["approvalHash"] != approvalHash {
		return importError("approval_mismatch", "approval hash does not match the preview")
	}
	if plan["uid"] != uid || plan["approvalHash"] != approvalHash || plan["slug"] != current["slug"] || plan["gatewayId"] != current["gatewayId"] {
		return importError("import_plan_missing", "approved import plan is unavailable")
	}
	preserve, ok := importObj(plan["workspacePolicy"])["preserveConvergedContextFiles"].(bool)
	if !ok || policy["preserveConvergedContextFiles"] != preserve {
		return importError("workspace_policy_changed", "workspace ownership changed after preview; preview the import again")
	}
	return nil
}

// Inventory and Doctor fields preserve insertion order. Re-encode scalar
// tokens so JSON escapes and number spellings in the upload do not change
// the digest of an otherwise identical validated config.
func normalizeImportTokens(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var out bytes.Buffer
	var start int64
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		end := dec.InputOffset()
		for start < end && (raw[start] == ',' || raw[start] == ':') {
			out.WriteByte(raw[start])
			start++
		}
		switch v := tok.(type) {
		case json.Delim:
			out.WriteByte(byte(v))
		case string, float64:
			if v == float64(0) {
				v = 0
			}
			b, err := importJSON(v)
			if err != nil {
				return nil, err
			}
			out.Write(b)
		default:
			out.Write(raw[start:end])
		}
		start = end
	}
}
