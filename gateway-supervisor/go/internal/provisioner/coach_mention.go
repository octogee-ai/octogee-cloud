package provisioner

import (
	"encoding/json"
	"maps"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

func mountedCoachAccount(current any, slug, owner string, channels []ChannelBinding, mounting map[string]any) map[string]any {
	root := asMap(asMap(asMap(current)["channels"])["mattermost"])
	account := asMap(asMap(root["accounts"])[slug+"-coach"])
	out := maps.Clone(mounting)
	if account["groups"] != nil {
		delete(out, "groups")
	}
	if groups := coachMentionGroups(root, account, slug, owner, channels, mounting); groups != nil {
		out["groups"] = groups
	}
	return out
}

func mountedAccountBaseURL(current any, accountID string, mounting map[string]any, platformOwned bool, mmURL string) any {
	existing := asMap(asMap(asMap(asMap(asMap(current)["channels"])["mattermost"])["accounts"])[accountID])
	if platformOwned {
		if mmURL != "" && existing["baseUrl"] == mmURL {
			return mmURL
		}
		return PlatformMattermostBaseURL
	}
	if baseURL, set := existing["baseUrl"]; set {
		return baseURL
	}
	if baseURL, set := mounting["baseUrl"]; set {
		return baseURL
	}
	return PlatformMattermostBaseURL
}

func coachMentionGroups(root, account map[string]any, slug, owner string, channels []ChannelBinding, mounting map[string]any) map[string]any {
	if !mattermostIDRe.MatchString(owner) || !managedCoachAccount(mounting, slug+"-coach", owner) || hasMentionPolicy(root) || hasMentionPolicy(account) {
		return nil
	}
	coach := -1
	for i, channel := range channels {
		if channel.Scope == "workspace" && channel.Kind == "coach-dm" {
			if coach >= 0 {
				return nil
			}
			coach = i
		}
	}
	if coach < 0 || !mattermostIDRe.MatchString(channels[coach].ChannelID) {
		return nil
	}
	for i, channel := range channels {
		if i != coach && channel.ChannelID == channels[coach].ChannelID {
			return nil
		}
	}
	return map[string]any{"*": map[string]any{}, channels[coach].ChannelID: map[string]any{"requireMention": false}}
}

func hasMentionPolicy(scope map[string]any) bool {
	_, chatmode := scope["chatmode"]
	_, requireMention := scope["requireMention"]
	return chatmode || requireMention || scope["groups"] != nil
}

func managedCoachAccount(account map[string]any, accountID, owner string) bool {
	expected, err := mmsecrets.SecretRef(accountID)
	if err != nil {
		return false
	}
	var ref map[string]any
	if raw, err := json.Marshal(account["botToken"]); err != nil || json.Unmarshal(raw, &ref) != nil {
		return false
	}
	var senders []string
	if raw, err := json.Marshal(account["groupAllowFrom"]); err != nil || json.Unmarshal(raw, &senders) != nil {
		return false
	}
	return ref["source"] == expected.Source && ref["provider"] == expected.Provider &&
		(ref["id"] == expected.ID || ref["id"] == "__OPENCLAW_REDACTED__") &&
		account["dmPolicy"] == "disabled" && account["groupPolicy"] == "open" &&
		len(senders) == 1 && senders[0] == owner
}
