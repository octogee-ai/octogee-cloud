package provisioner

import "testing"

func TestMountOverAListRosterWritesTheList(t *testing.T) {
	withAndWithoutACoachChannel(t, func(t *testing.T, channels []ChannelBinding) {
		patch := isolatedMountPatchIn(t, channels, map[string]any{"agents": map[string]any{"list": []any{
			map[string]any{"id": "octogee-alice-coach", "name": "Octo (alice)", "model": "platform-openai/gpt-6-luna"},
		}}}, nil)
		agents := asMap(patch["agents"])
		if entries, written := agents["entries"]; written {
			t.Errorf("agents.entries = %v, want no keyed roster written over a list roster", entries)
		}
		list, _ := agents["list"].([]any)
		ids := []any{}
		for _, entry := range list {
			ids = append(ids, asMap(entry)["id"])
		}
		if len(ids) != 2 || ids[0] != "octogee-alice-coach" || ids[1] != SafeDefaultAgentID {
			t.Errorf("agents.list ids = %v, want the coach and the safe default agent", ids)
		}
	})
}
