package modelcredential

import "strings"

func str(v any) string    { s, _ := v.(string); return s }
func positive(v any) bool { n, ok := v.(float64); return ok && n > 0 }

func GooglePlanError(v map[string]any) string {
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
