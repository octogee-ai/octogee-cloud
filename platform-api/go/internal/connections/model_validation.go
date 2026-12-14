package connections

import (
	"encoding/json"
	"strings"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/modelcredential"
)

func claudeTokenError(raw string) string {
	s := strings.TrimSpace(raw)
	switch {
	case s == "":
		return "empty token"
	case len(s) > 32768:
		return "token too large"
	case !strings.HasPrefix(s, "sk-ant-oat"):
		return "not a Claude subscription token — expected an sk-ant-oat… token from `claude setup-token`"
	}
	return ""
}
func positive(v any) bool { n, ok := v.(float64); return ok && n > 0 }
func subscriptionCredentialError(p, raw string) string {
	s := strings.TrimSpace(raw)
	label, invalid := "credential", "Claude SSO credential is not valid JSON"
	if p == "openai" {
		label, invalid = "payload", "not valid JSON"
	} else if p == "google" {
		invalid = "Google plan credential is not valid JSON"
	}
	if s == "" {
		return "empty " + label
	}
	if len(raw) > 32768 {
		return label + " too large"
	}
	if p == "anthropic" && !strings.HasPrefix(s, "{") {
		return claudeTokenError(s)
	}
	var data any
	if json.Unmarshal([]byte(s), &data) != nil {
		return invalid
	}
	v, _ := data.(map[string]any)
	switch p {
	case "openai":
		if v == nil {
			return "not a JSON object"
		}
		if str(v["auth_mode"]) == "" {
			return "missing auth_mode"
		}
		tokens, _ := v["tokens"].(map[string]any)
		if tokens == nil {
			return "missing tokens object"
		}
		for _, k := range []string{"access_token", "refresh_token"} {
			if str(tokens[k]) == "" {
				return "missing tokens." + k
			}
		}
	case "anthropic":
		oauth, _ := v["claudeAiOauth"].(map[string]any)
		if oauth == nil {
			return "missing claudeAiOauth object"
		}
		for _, k := range []string{"accessToken", "refreshToken"} {
			if str(oauth[k]) == "" {
				return "missing claudeAiOauth." + k
			}
		}
		if !positive(oauth["expiresAt"]) {
			return "invalid claudeAiOauth.expiresAt"
		}
	case "google":
		if why := modelcredential.GooglePlanError(v); why != "" {
			return "google-plan credential: " + why
		}
	default:
		return "unsupported provider"
	}
	return ""
}
