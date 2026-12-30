package operator

import (
	"slices"
	"strings"
	"testing"
)

func TestSecretRotation(t *testing.T) {
	t.Parallel()
	const old, chosen = "old-value", "chosen-value"
	for name, tc := range map[string]struct {
		args, input, stored, secret, key string
		arrange                          func(*secretManager)
		restarted                        []string
		value, reason                    string
	}{
		"provider key": {args: "--env=test --yes anthropic", input: chosen, stored: "ANTHROPIC_API_KEY", secret: "octogee-anthropic", key: "api_key", value: chosen,
			restarted: []string{"deployment/llm-broker"}},
		"generated bearer": {args: "--env=test --yes model-key-issuer", stored: "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", secret: "gateway-model-key-issuer", key: "bearer_token",
			restarted: []string{"deployment/octogee-api", "deployment/glm-controller"}},
		"social bearer": {args: "--env=test --yes social-notification-bearer", stored: "SOCIAL_NOTIFICATION_BEARER_TOKEN", secret: "social-notification-bearer", key: "bearer-token",
			restarted: []string{"deployment/octogee-api"}},
		"declined":                   {args: "--env=test model-key-issuer", stored: "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", secret: "gateway-model-key-issuer", key: "bearer_token", value: old},
		"Secret Manager is readonly": {args: "--env=test --yes model-key-issuer", stored: "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", secret: "gateway-model-key-issuer", key: "bearer_token", value: old, arrange: func(m *secretManager) { m.fail = "secrets " }, reason: "Could not write to Secret Manager"},
		"no value":                   {args: "--env=test --yes anthropic", stored: "ANTHROPIC_API_KEY", secret: "octogee-anthropic", key: "api_key", value: old, reason: "No value provided"},
		"unattended production":      {args: "--env=prod --yes model-key-issuer", stored: "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", secret: "gateway-model-key-issuer", key: "bearer_token", value: old, reason: "--yes cannot be used with prod"},
		"disposable namespace":       {args: "--env=custom --yes model-key-issuer", stored: "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", secret: "gateway-model-key-issuer", key: "bearer_token", value: old, reason: "non-rotatable by design"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			install := newInstallation(t, "test-central", "", nil)
			stored := install.target.FirebaseProjectID + "/" + tc.stored
			install.manager.secrets[stored] = []secretVersion{{"ENABLED", old}}
			install.cluster.secrets[tc.secret] = map[string]string{tc.key: old}
			if tc.arrange != nil {
				tc.arrange(install.manager)
			}
			script := install.script(t, "rotate-secret.sh", strings.Fields(tc.args)...)
			script.Env["ANTHROPIC_API_KEY"] = tc.input
			ran := script.Run(t)
			if tc.reason == "" {
				ran.Succeeded(t)
			} else {
				ran.Refused(t, tc.reason)
			}
			kept, cached := install.manager.latest(stored), install.cluster.secrets[tc.secret][tc.key]
			if kept != cached || tc.value != "" && kept != tc.value || tc.value == "" && (kept == old || len(kept) < 32) {
				t.Errorf("Secret Manager holds %q and the cluster %q", kept, cached)
			}
			if !slices.Equal(install.cluster.restarted, tc.restarted) {
				t.Errorf("restarted %v, want %v", install.cluster.restarted, tc.restarted)
			}
			if strings.Contains(ran.Output(), kept) {
				t.Errorf("printed the value:\n%s", ran.Output())
			}
		})
	}
}
