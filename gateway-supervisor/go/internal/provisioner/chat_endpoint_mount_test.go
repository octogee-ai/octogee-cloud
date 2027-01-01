package provisioner

import "testing"

func TestIsolatedMountKeepsTheChatEndpointOfAnAccount(t *testing.T) {
	withAndWithoutACoachChannel(t, func(t *testing.T, channels []ChannelBinding) {
		patch := isolatedMountPatchIn(t, channels, map[string]any{
			"agents": map[string]any{"entries": map[string]any{}},
			"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{
				"alice-coach": map[string]any{"baseUrl": "https://chat.example"},
			}}},
		}, nil)
		account := asMap(asMap(asMap(asMap(patch["channels"])["mattermost"])["accounts"])["alice-coach"])
		if account["baseUrl"] != "https://chat.example" {
			t.Errorf("coach account baseUrl = %v, want the endpoint already set on the isolated gateway", account["baseUrl"])
		}
	})
}

func TestMountedAccountBaseURL(t *testing.T) {
	const mmURL = "http://mattermost:8065"
	current := func(baseURL any) any {
		account := map[string]any{}
		if baseURL != nil {
			account["baseUrl"] = baseURL
		}
		return map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": account}}}}
	}
	mounting := map[string]any{"baseUrl": PlatformMattermostBaseURL}
	for _, tc := range []struct {
		name          string
		current       any
		mounting      map[string]any
		platformOwned bool
		mmURL         string
		want          any
	}{
		{"shared, resolved endpoint kept", current(mmURL), mounting, true, mmURL, mmURL},
		{"shared, other endpoint replaced", current("https://chat.example"), mounting, true, mmURL, PlatformMattermostBaseURL},
		{"shared, no MM_URL", current(""), mounting, true, "", PlatformMattermostBaseURL},
		{"shared, no account", map[string]any{}, mounting, true, mmURL, PlatformMattermostBaseURL},
		{"isolated, existing endpoint kept", current("https://chat.example"), mounting, false, mmURL, "https://chat.example"},
		{"isolated, mounted endpoint", current(nil), map[string]any{"baseUrl": "https://mounted.example"}, false, mmURL, "https://mounted.example"},
		{"isolated, no endpoint", current(nil), map[string]any{}, false, mmURL, PlatformMattermostBaseURL},
	} {
		if got := mountedAccountBaseURL(tc.current, "alice-coach", tc.mounting, tc.platformOwned, tc.mmURL); got != tc.want {
			t.Errorf("%s: baseUrl = %v, want %v", tc.name, got, tc.want)
		}
	}
}
