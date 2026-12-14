package provisioner

import (
	"encoding/json"
	"testing"
)

func TestMountedCoachAccountFollowsTheCoachMentionPolicy(t *testing.T) {
	const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	const coachDM = "cccccccccccccccccccccccccc"
	ownerID := owner
	built, err := BuildMattermostAccountsMap("alice", &ownerID, "coach-pat", nil)
	if err != nil {
		t.Fatal(err)
	}
	coachDMs := []ChannelBinding{{Scope: "workspace", Kind: "coach-dm", ChannelID: coachDM}}
	ownGroups := map[string]any{"dddddddddddddddddddddddddd": map[string]any{"requireMention": true}}
	withAccount := func(root, account map[string]any) any {
		mm := map[string]any{"accounts": map[string]any{"alice-coach": account}}
		for k, v := range root {
			mm[k] = v
		}
		return map[string]any{"channels": map[string]any{"mattermost": mm}}
	}
	for _, tc := range []struct {
		name     string
		current  any
		channels []ChannelBinding
		groups   any
		kept     bool
	}{
		{"keeps an existing groups map", withAccount(nil, map[string]any{"groups": ownGroups}), coachDMs, nil, true},
		{"adds the mention default for the one coach channel", withAccount(nil, map[string]any{}), coachDMs, map[string]any{"*": map[string]any{}, coachDM: map[string]any{"requireMention": false}}, false},
		{"clears groups when the channel level sets a mention policy", withAccount(map[string]any{"chatmode": "onmessage"}, map[string]any{}), coachDMs, nil, false},
		{"clears groups without exactly one coach channel", withAccount(nil, map[string]any{}), append(coachDMs, ChannelBinding{Scope: "workspace", Kind: "coach-dm", ChannelID: "eeeeeeeeeeeeeeeeeeeeeeeeee"}), nil, false},
		{"clears groups when the coach channel also serves another binding", withAccount(nil, map[string]any{}), append(coachDMs, ChannelBinding{Scope: "project", Kind: "project", ChannelID: coachDM}), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mountedCoachAccount(tc.current, "alice", owner, tc.channels, built["alice-coach"].(map[string]any))
			groups, present := got["groups"]
			if tc.kept {
				if present {
					t.Fatalf("mount would overwrite the existing groups: %v", groups)
				}
				return
			}
			want, _ := json.Marshal(tc.groups)
			have, _ := json.Marshal(groups)
			if !present || string(want) != string(have) {
				t.Fatalf("groups = %s (present %t), want %s", have, present, want)
			}
		})
	}
}
