package operator

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"slices"
	"strings"
	"testing"
)

func signingPair(t *testing.T, signer crypto.Signer) map[string]string {
	t.Helper()
	private, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		t.Fatal(err)
	}
	encode := func(kind string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
	}
	return map[string]string{"secret": encode("PRIVATE KEY", private), "public-key": encode("PUBLIC KEY", public)}
}

func ed25519Secret(t *testing.T) map[string]string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signingPair(t, key)
}

func filled(keys string) map[string]string {
	data := map[string]string{}
	for _, key := range strings.Fields(keys) {
		data[key] = "value-of-" + key
	}
	return data
}

// deployable is an installation whose namespace holds everything a launch needs.
func deployable(t *testing.T, namespace string) *installation {
	t.Helper()
	install := newInstallation(t, "test-central", namespace, nil)
	install.cluster.secrets = map[string]map[string]string{
		"agent-store-postgres":       filled("admin-dsn client-dsn"),
		"platform-state-postgres":    filled("host database sslmode migration-user migration-password runtime-user runtime-password"),
		"octogee-anthropic":          filled("api_key"),
		"octogee-openrouter":         filled("api_key"),
		"gateway-model-key-issuer":   filled("bearer_token"),
		"social-notification-bearer": filled("bearer-token"),
		"google-oauth":               filled("client_id client_secret picker_client_id picker_api_key picker_app_id"),
		"connect-state-secret":       filled("secret"),
		"gitea-token":                filled("token"),
		"mattermost-gateway":         filled("admin_user admin_pass admin_token admin_token_id admin_token_fingerprint team_id admin_user_id"),
		"mattermost-cloud-sql":       {"password": "mattermost-database"},
		"agent-control-router":       ed25519Secret(t),
		"byot-sync-internal":         ed25519Secret(t),
	}
	return install
}

func TestSecretVerificationBeforeADeploy(t *testing.T) {
	t.Parallel()
	const gateway = "mattermost-gateway"
	set := func(name, key, value string) func(*testing.T, *installation) {
		return func(_ *testing.T, i *installation) { i.cluster.secrets[name][key] = value }
	}
	drop := func(name string) func(*testing.T, *installation) {
		return func(_ *testing.T, i *installation) { delete(i.cluster.secrets, name) }
	}
	blank := func(_ *testing.T, i *installation) {
		for key := range i.cluster.secrets[gateway] {
			i.cluster.secrets[gateway][key] = ""
		}
	}
	for name, tc := range map[string]struct {
		arrange func(*testing.T, *installation)
		args    string
		reasons []string
	}{
		"complete":                             {args: "--env=test"},
		"Mattermost is not set up before Helm": {args: "--env=test --phase=bootstrap", arrange: blank},
		"Mattermost is not set up at launch":   {args: "--env=test", arrange: blank, reasons: []string{"mattermost-gateway/admin_token — EMPTY", "mattermost-gateway/team_id — EMPTY", "7 issue(s) found"}},
		"no Mattermost secret before Helm":     {args: "--env=test --phase=bootstrap", arrange: drop(gateway), reasons: []string{"mattermost-gateway — MISSING", "1 issue(s) found"}},
		"blank provider key before Helm":       {args: "--env=test --phase=bootstrap", arrange: set("octogee-anthropic", "api_key", ""), reasons: []string{"octogee-anthropic/api_key — EMPTY", "1 issue(s) found"}},
		"placeholder provider key":             {args: "--env=test", arrange: set("octogee-openrouter", "api_key", "placeholder"), reasons: []string{"octogee-openrouter/api_key — EMPTY"}},
		"no platform database secret":          {args: "--env=test", arrange: drop("platform-state-postgres"), reasons: []string{"platform-state-postgres — MISSING"}},
		"unencrypted platform database":        {args: "--env=test", arrange: set("platform-state-postgres", "sslmode", ""), reasons: []string{"platform-state-postgres/sslmode — EMPTY"}},
		"custom namespace without a database":  {args: "--env=custom --namespace=feat-review", arrange: drop("platform-state-postgres")},
		"shared secret as a signing key":       {args: "--env=test", arrange: set("agent-control-router", "secret", strings.Repeat("f", 64)), reasons: []string{"agent-control-router — INVALID Ed25519 keypair", "1 issue(s) found"}},
		"private key in the public field": {args: "--env=test", arrange: func(_ *testing.T, i *installation) {
			i.cluster.secrets["byot-sync-internal"]["public-key"] += i.cluster.secrets["byot-sync-internal"]["secret"]
		}, reasons: []string{"byot-sync-internal — INVALID Ed25519 keypair", "1 issue(s) found"}},
		"mismatched signing keys": {args: "--env=test", arrange: func(t *testing.T, i *installation) {
			i.cluster.secrets["byot-sync-internal"]["public-key"] = ed25519Secret(t)["public-key"]
		}, reasons: []string{"byot-sync-internal — INVALID Ed25519 keypair", "1 issue(s) found"}},
		"another signing algorithm": {args: "--env=test", arrange: func(t *testing.T, i *installation) {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			i.cluster.secrets["agent-control-router"] = signingPair(t, key)
		}, reasons: []string{"agent-control-router — INVALID Ed25519 keypair", "1 issue(s) found"}},
		"stale Mattermost database password": {args: "--env=test", arrange: set("mattermost-cloud-sql", "password", "stale"), reasons: []string{"mattermost-cloud-sql/password differs from Secret Manager", "1 issue(s) found"}},
		"unreadable Mattermost password":     {args: "--env=test", arrange: func(_ *testing.T, i *installation) { i.manager.fail = "secrets versions access" }, reasons: []string{"MM_DB_PASSWORD — MISSING OR EMPTY", "1 issue(s) found"}},
		"unknown phase":                      {args: "--env=test --phase=preflight", reasons: []string{"--phase must be bootstrap or launch"}},
		"target of another environment":      {args: "--env=prod --deployment-target=test-central", reasons: []string{"does not belong to environment"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			args := strings.Fields(tc.args)
			namespace := ""
			if slices.Contains(args, "--env=custom") {
				namespace = "feat-review"
			}
			install := deployable(t, namespace)
			if tc.arrange != nil {
				tc.arrange(t, install)
			}
			result := install.run(t, "verify-secrets.sh", args...)
			if len(tc.reasons) == 0 {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reasons...)
			}
			for name, data := range install.cluster.secrets {
				for key, value := range data {
					if len(value) > len("placeholder") && strings.Contains(result.Output(), strings.TrimSpace(value)) {
						t.Errorf("printed %s/%s", name, key)
					}
				}
			}
			result.Never(t, "apply")
			result.Never(t, "secrets versions add")
		})
	}
}
