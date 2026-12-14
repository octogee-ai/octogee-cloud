package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

type importObject = map[string]any

func transferError(code, message string) error {
	return &AgentImportError{Code: code, Message: message}
}

type importConfigWriter struct {
	dir, coach string
	invoke     func(context.Context, string, importObject) (json.RawMessage, error)
}

func (rt *defaultAgentImportRuntime) configWriter(slug string) importConfigWriter {
	dir := rt.getenv("OPENCLAW_DIR")
	if dir == "" {
		dir = "/home/node/.openclaw"
	}
	if rt.invokeConfig != nil {
		return importConfigWriter{dir: dir, coach: "octogee-" + slug + "-coach", invoke: rt.invokeConfig}
	}
	return importConfigWriter{dir: dir, coach: "octogee-" + slug + "-coach", invoke: func(ctx context.Context, method string, params importObject) (json.RawMessage, error) {
		return openclawrpc.InvokeLocalOpenClaw(ctx, rt.store.gatewayID, rt.getenv, nil, 30*time.Second, method, params)
	}}
}

// Keep both OpenClaw roster shapes. Entries are keyed by ID and must never
// acquire an id field. The legacy list must remain ordered and unambiguous.
type importRoster struct {
	hash    string
	keyed   bool
	order   []string
	members map[string]importObject
}

func (w importConfigWriter) read(ctx context.Context) (*importRoster, error) {
	raw, err := w.invoke(ctx, "config.get", importObject{})
	var result struct {
		Hash   string
		Config struct {
			Agents struct {
				Entries map[string]importObject
				List    []importObject
			}
		}
	}
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Hash == "" {
		return nil, transferError("config_get_failed", "OpenClaw returned no usable configuration")
	}
	agents := result.Config.Agents
	r := &importRoster{hash: result.Hash, keyed: agents.Entries != nil, members: agents.Entries}
	if !r.keyed {
		r.members = make(map[string]importObject, len(agents.List))
		for _, entry := range agents.List {
			id, _ := entry["id"].(string)
			if id == "" || r.members[id] != nil {
				return nil, transferError("config_rollback_unsafe", "OpenClaw agent list is not safely keyed")
			}
			r.order = append(r.order, id)
			r.members[id] = entry
		}
	}
	if r.members[w.coach] == nil {
		return nil, transferError("coach_config_missing", "Octogee agent config is missing")
	}
	return r, nil
}

// Only reverse the leaves the import owns. A missing field is removed with
// JSON Merge Patch null. Neither input is modified, including nested objects.
func importMergePatch(before, patch importObject) (next, reverse importObject) {
	next = maps.Clone(before)
	if next == nil {
		next = importObject{}
	}
	reverse = make(importObject, len(patch))
	for k, v := range patch {
		reverse[k] = before[k]
		if nested, ok := toMap(v); ok {
			prior, exists := toMap(before[k])
			merged, undo := importMergePatch(prior, nested)
			next[k] = merged
			if exists {
				reverse[k] = undo
			}
		} else if v == nil {
			delete(next, k)
		} else {
			next[k] = v
		}
	}
	return next, reverse
}

func (w importConfigWriter) write(ctx context.Context, before *importRoster, patch importObject) error {
	agents := importObject{"entries": importObject{w.coach: patch}}
	if !before.keyed {
		delta := maps.Clone(patch)
		delta["id"] = w.coach
		agents = importObject{"list": []importObject{delta}}
	}
	raw, err := json.Marshal(importObject{"agents": agents})
	if err != nil {
		return err
	}
	_, err = w.invoke(ctx, "config.patch", importObject{"baseHash": before.hash, "raw": string(raw)})
	return err
}

func (w importConfigWriter) healthy(ctx context.Context) error {
	if _, err := w.invoke(ctx, "health", importObject{}); err != nil {
		return transferError("openclaw_not_ready", "OpenClaw health check failed")
	}
	return nil
}

func (w importConfigWriter) matches(before, after *importRoster, expected importObject) bool {
	members := maps.Clone(before.members)
	members[w.coach] = expected
	return before.keyed == after.keyed && reflect.DeepEqual(before.order, after.order) && sameImportJSON(members, after.members)
}

type configPurpose int

const (
	importWorkspacePolicy configPurpose = iota
	importPreference
	restoreImport
)

// Apply ownership first. Only optional preferences may fall back to the
// verified baseline. A lost acknowledgement is resolved by reading back the
// complete roster, never by overwriting a concurrent config change.
func (w importConfigWriter) patch(ctx context.Context, delta importObject, purpose configPurpose, checkpoint func(importObject) error) (outcome string, err error) {
	if len(delta) == 0 {
		return "unchanged", nil
	}
	if _, exists := delta["id"]; exists {
		return "", transferError("config_changed", "agent ID cannot be patched")
	}
	lease, ok, err := openclawcontrol.AcquireSystemConfigMutationLease(w.dir, nil)
	if err != nil || !ok {
		return "", transferError("workspace_busy", "system config writer lock is busy")
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	before, err := w.read(ctx)
	if err != nil {
		return "", err
	}
	agent := before.members[w.coach]
	expected, reverse := importMergePatch(agent, delta)
	if purpose != restoreImport {
		if err := checkpoint(reverse); err != nil {
			return "", err
		}
	}
	writeErr := w.write(ctx, before, delta)
	after, err := w.read(ctx)
	if err != nil {
		return "", err
	}
	if !w.matches(before, after, expected) {
		if !w.matches(before, after, agent) {
			return "", transferError("config_changed", "OpenClaw configuration changed during import")
		}
		switch purpose {
		case importPreference:
			return "safe_baseline", w.healthy(ctx)
		case importWorkspacePolicy:
			return "", transferError("workspace_runtime_policy_failed", "OpenClaw rejected required workspace ownership")
		default:
			return "", transferError("config_readback_failed", "OpenClaw did not restore the previous settings")
		}
	}
	if purpose != importPreference {
		return "applied", w.healthy(ctx)
	}
	if writeErr == nil && w.healthy(ctx) == nil {
		return "applied", nil
	}
	if !sameImportJSON(expected, agent) {
		// Re-read before reversing the failed optional patch. Never revert an
		// unrelated write that occurred while the health check was running.
		current, err := w.read(ctx)
		if err != nil {
			return "", err
		}
		if !w.matches(before, current, expected) {
			return "", transferError("config_changed", "OpenClaw configuration changed during import")
		}
		_ = w.write(ctx, current, reverse)
		restored, err := w.read(ctx)
		if err != nil {
			return "", err
		}
		if !w.matches(before, restored, agent) {
			return "", transferError("config_readback_failed", "OpenClaw did not restore the safe baseline")
		}
	}
	return "safe_baseline", w.healthy(ctx)
}
