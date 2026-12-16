package prebootconfig

import "testing"

func TestSharedSafeDefaultAgentWorksInTheRuntimeDir(t *testing.T) {
	config := map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
	lookup := func(name string) string {
		return map[string]string{"GATEWAY_CLASS": "shared", "OPENCLAW_DIR": "/srv/openclaw"}[name]
	}
	if _, err := ApplySharedMattermostRoutingSafetyPatch(config, lookup, nil); err != nil {
		t.Fatal(err)
	}
	safe := asMapForTest(asMapForTest(asMapForTest(config["agents"])["entries"])[SafeDefaultAgentID])
	if safe["workspace"] != "/srv/openclaw/workspace-"+SafeDefaultAgentID {
		t.Errorf("safe default agent workspace = %v, want it under the runtime dir", safe["workspace"])
	}
}

func asMapForTest(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
