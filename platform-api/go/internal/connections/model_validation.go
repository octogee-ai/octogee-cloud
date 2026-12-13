package connections

import (
	"encoding/json"
	"strings"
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
		if why := googlePlanError(v); why != "" {
			return "google-plan credential: " + why
		}
	default:
		return "unsupported provider"
	}
	return ""
}

func googlePlanError(v map[string]any) string {
	nonempty := func(x any) bool { return strings.TrimSpace(str(x)) != "" }
	_, typed := v["type"]
	_, named := v["provider"]
	_, refreshExpires := v["refreshExpiresAt"]
	dpop, _ := v["dpop"].(map[string]any)
	jwk, _ := dpop["jwk"].(map[string]any)
	_, nonce := dpop["nonce"]
	switch {
	case v == nil:
		return "expected JSON object"
	case typed && v["type"] != "oauth":
		return "expected type oauth"
	case named && v["provider"] != "google":
		return "expected provider google"
	case !nonempty(v["access"]):
		return "missing access token"
	case !nonempty(v["refresh"]):
		return "missing refresh token"
	case !positive(v["expires"]):
		return "invalid expires"
	case dpop == nil:
		return "missing dpop object"
	case jwk == nil:
		return "missing dpop.jwk object"
	case jwk["kty"] != "EC" || jwk["crv"] != "P-256":
		return "dpop.jwk must be EC P-256"
	case !nonempty(jwk["x"]) || !nonempty(jwk["y"]) || !nonempty(jwk["d"]):
		return "missing dpop.jwk EC coordinates"
	case nonce && !nonempty(dpop["nonce"]):
		return "invalid dpop.nonce"
	case refreshExpires && !positive(v["refreshExpiresAt"]):
		return "invalid refreshExpiresAt"
	}
	return ""
}
