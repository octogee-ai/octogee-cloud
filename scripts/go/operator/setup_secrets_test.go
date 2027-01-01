package operator

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

const centralProject = "octogee"

var providerKeys = map[string]string{
	"ANTHROPIC_API_KEY": "anthropic-value", "OPENROUTER_API_KEY": "openrouter-value", "OPENAI_API_KEY": "openai-value",
	"BRAVE_API_KEY": "brave-value", "GITHUB_CLIENT_ID": "github-id", "GITHUB_CLIENT_SECRET": "github-value",
	"GOOGLE_CLIENT_ID": "google-id", "GOOGLE_CLIENT_SECRET": "google-value", "GOOGLE_PICKER_CLIENT_ID": "picker-id",
	"GOOGLE_PICKER_API_KEY": "picker-value", "GOOGLE_PICKER_APP_ID": "picker-app",
}

var mattermostBootstrap = map[string]string{
	"admin_user": "admin", "admin_pass": "pass", "admin_token": "token", "admin_token_id": "token-id",
	"admin_token_fingerprint": "print", "team_id": "team", "admin_user_id": "user-id",
}

// installation is one environment that setup-secrets.sh can be run against more than once.
type installation struct {
	root    string
	envFile string
	target  deploymentTarget
	manager *secretManager
	cluster *cluster
	openAI  string
}

func newInstallation(t *testing.T, targetID, namespace string, env map[string]string) *installation {
	t.Helper()
	selected := target(t, targetID)
	database, data := selected.CloudSQL.ProjectID, selected.FirebaseProjectID
	prefix := "agent-store-postgres-"
	file := ".env.test"
	if strings.HasSuffix(targetID, "-west") {
		file = ".env." + targetID
	}
	if namespace == "" {
		namespace = selected.Namespace
	} else {
		prefix += namespace + "-"
		file = ".env." + namespace
	}
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	manager := newSecretManager(map[string]string{
		database + "/" + selected.CloudSQL.MattermostPasswordSecret: "mattermost-database",
		database + "/" + selected.CloudSQL.GiteaPasswordSecret:      "gitea-database",
		data + "/" + prefix + "admin-dsn":                           "admin-dsn",
		data + "/" + prefix + "client-dsn":                          "client-dsn",
		data + "/platform-state-postgres-migration-password":        "migration-value",
		data + "/platform-state-postgres-runtime-password":          "runtime-value",
	})
	return &installation{
		root: checkout(t, map[string]string{file: envFile(env), "deployment-targets.json": string(targets)}), envFile: file, target: selected, manager: manager, openAI: "200",
		cluster: &cluster{context: selected.context(), selected: "another-cluster", namespace: namespace, secrets: map[string]map[string]string{}, drifts: true},
	}
}

func envFile(values map[string]string) string {
	var lines strings.Builder
	for name, value := range values {
		lines.WriteString(name + "=\"" + value + "\"\n")
	}
	return lines.String()
}

var color = regexp.MustCompile("\x1b\\[[0-9;]*m")

func (i *installation) script(t *testing.T, script string, args ...string) scripttest.Script {
	return scripttest.Script{
		Path: filepath.Join(i.root, "scripts", script), Args: args, Dir: i.root,
		Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": filepath.Join(i.root, "deployment-targets.json")},
		Tools: tools{"go": targettest.Go(t), "gcloud": i.manager.gcloud(t), "kubectl": i.cluster.kubectl(t),
			"curl": func(call) reply { return scripttest.Out(i.openAI) }},
	}
}

func (i *installation) run(t *testing.T, script string, args ...string) scripttest.Result {
	t.Helper()
	result := i.script(t, script, args...).Run(t)
	leavesNoKeyFiles(t, result)
	result.Stdout = color.ReplaceAllString(result.Stdout, "")
	return result
}

func (i *installation) bootstrapServices() {
	i.cluster.secrets["mattermost-gateway"] = mattermostBootstrap
	i.manager.secrets[i.target.CloudSQL.ProjectID+"/gitea-api-token-test"] = []secretVersion{{"ENABLED", "gitea-value"}}
}

func ed25519Pair(t *testing.T, name string, secret map[string]string, private, public string) {
	t.Helper()
	decode := func(text string) []byte {
		block, _ := pem.Decode([]byte(text))
		if block == nil {
			t.Fatalf("%s is not PEM", name)
		}
		return block.Bytes
	}
	signer, err := x509.ParsePKCS8PrivateKey(decode(secret[private]))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := x509.ParsePKIXPublicKey(decode(secret[public]))
	if err != nil {
		t.Fatal(err)
	}
	key, ok := signer.(ed25519.PrivateKey)
	if !ok || !key.Public().(ed25519.PublicKey).Equal(verifier) {
		t.Errorf("%s does not hold a matching Ed25519 pair", name)
	}
}

func TestSecretSetupFillsAnEnvironmentOnceAndThenLeavesItAlone(t *testing.T) {
	t.Parallel()
	env := maps.Clone(providerKeys)
	for _, name := range []string{"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET"} {
		env[name] = "login " + name
	}
	install := newInstallation(t, "test-west", "", env)
	bootstrap := install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=bootstrap", "--yes").Succeeded(t)
	if !strings.Contains(bootstrap.Stdout, "Bootstrap secrets created") {
		t.Errorf("no bootstrap summary:\n%s", bootstrap.Stdout)
	}
	install.run(t, "verify-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=bootstrap").Succeeded(t)
	secrets, data, central := install.cluster.secrets, install.target.FirebaseProjectID, install.target.CloudSQL.ProjectID

	for name, want := range map[string]map[string]string{
		"agent-store-postgres": {"admin-dsn": "admin-dsn", "client-dsn": "client-dsn"},
		"mattermost-cloud-sql": {"password": "mattermost-database"},
		"octogee-anthropic":    {"api_key": "anthropic-value"},
		"octogee-openrouter":   {"api_key": "openrouter-value"},
		"octogee-openai":       {"api_key": "openai-value"},
		"octogee-brave":        {"key": "brave-value"},
		"github-oauth":         {"client_id": "github-id", "client_secret": "github-value"},
		"google-oauth":         {"client_id": "google-id", "client_secret": "google-value", "picker_client_id": "picker-id", "picker_api_key": "picker-value", "picker_app_id": "picker-app"},
		"platform-state-postgres": {"host": "10.89.0.11", "port": "5432", "database": "platform", "sslmode": "require",
			"migration-user": "platform_migrator", "migration-password": "migration-value", "runtime-user": "platform_state", "runtime-password": "runtime-value"},
		"connect-state-secret":       {"secret": install.manager.latest(central + "/connect-state-secret-test")},
		"gateway-model-key-issuer":   {"bearer_token": install.manager.latest(data + "/GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN")},
		"social-notification-bearer": {"bearer-token": install.manager.latest(data + "/SOCIAL_NOTIFICATION_BEARER_TOKEN")},
	} {
		if !reflect.DeepEqual(secrets[name], want) {
			t.Errorf("%s holds %v, want %v", name, secrets[name], want)
		}
		for key, value := range secrets[name] {
			if value == "" {
				t.Errorf("%s/%s is empty", name, key)
			}
		}
	}
	if _, found := secrets["microsoft-oauth"]; found {
		t.Error("created credentials for a disabled provider")
	}
	for name, stored := range map[string]string{"agent-control-router": "agent-control-router-ed25519-test", "byot-sync-internal": "byot-sync-internal-ed25519-test"} {
		ed25519Pair(t, name, secrets[name], "secret", "public-key")
		if strings.TrimSpace(install.manager.latest(central+"/"+stored)) != strings.TrimSpace(secrets[name]["secret"]) {
			t.Errorf("%s is not the key kept in Secret Manager", name)
		}
	}
	ed25519Pair(t, "octogee-fleet-controller", secrets["octogee-fleet-controller"], "private-key", "public-key")

	gateways := []string{"gateway-auth-token-shared-a", "gateway-auth-token-shared-b", "gateway-auth-token-shared-c", "gateway-auth-token-shared-d"}
	member := "serviceAccount:octogee-gateway@" + data + ".iam.gserviceaccount.com roles/secretmanager."
	for _, name := range gateways {
		if got := install.manager.bindings[data+"/"+name]; !slices.Equal(got, []string{member + "secretVersionAdder", member + "secretAccessor", member + "secretVersionManager"}) {
			t.Errorf("%s grants %v", name, got)
		}
	}
	if len(install.manager.bindings) != len(gateways) {
		t.Errorf("granted access to other secrets: %v", install.manager.bindings)
	}
	wantNames := append(gateways, "agent-store-postgres-admin-dsn", "agent-store-postgres-client-dsn", "platform-state-postgres-migration-password",
		"platform-state-postgres-runtime-password", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "OPENAI_API_KEY",
		"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET",
		"GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET", "GOOGLE_PICKER_CLIENT_ID", "GOOGLE_PICKER_API_KEY", "GOOGLE_PICKER_APP_ID",
		"GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", "SOCIAL_NOTIFICATION_BEARER_TOKEN", "FLEET_CONTROLLER_PRIVATE_KEY", "FLEET_CONTROLLER_PUBLIC_KEY", "DISCORD_OPS_WEBHOOK_URL")
	slices.Sort(wantNames)
	if got := install.manager.names(data); !slices.Equal(got, wantNames) {
		t.Errorf("Secret Manager holds\n%v, want\n%v", got, wantNames)
	}
	for _, name := range []string{".env.test-west", ".env.local"} {
		info, err := os.Stat(filepath.Join(install.root, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", name, info, err)
		}
		if !strings.Contains(read(t, filepath.Join(install.root, name)), "GOOGLE_CLIENT_ID=google-id\n") {
			t.Errorf("%s lacks the resolved Google client", name)
		}
	}

	incomplete := install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=launch", "--yes").Refused(t, "mattermost-gateway / admin_pat", "MISSING", "Secret setup incomplete")
	if strings.Contains(incomplete.Output(), "All launch secrets materialized") {
		t.Error("announced a complete launch with inputs missing")
	}
	install.bootstrapServices()
	secrets["gitea-token"] = map[string]string{"token": "gitea-value"}
	before, versions := install.cluster.snapshot(), len(install.manager.secrets)
	launch := install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=launch", "--yes").Succeeded(t)
	upgradesOnlyWithTargetValues(t, bootstrap.Stdout+launch.Stdout, "test-west", target(t, "test-west").context(), 1)
	if !strings.Contains(launch.Stdout, "All launch secrets materialized") {
		t.Errorf("no launch summary:\n%s", launch.Stdout)
	}
	install.run(t, "verify-secrets.sh", "--env=test", "--deployment-target=test-west").Succeeded(t)
	if after := install.cluster.snapshot(); !reflect.DeepEqual(after, before) {
		t.Errorf("a rerun changed\n%v to\n%v", before, after)
	}
	launch.Never(t, "secrets versions add")
	launch.Never(t, "secrets versions destroy")
	if len(install.manager.secrets) != versions {
		t.Error("a rerun created secrets")
	}
}

// A provider key may exist in Secret Manager, in the namespace and in the env file at once.
func TestProviderKeysComeFromTheirSourceOfTruth(t *testing.T) {
	t.Parallel()
	fields := map[string]struct{ secret, key, project string }{
		"ANTHROPIC_API_KEY":  {"octogee-anthropic", "api_key", ""},
		"OPENROUTER_API_KEY": {"octogee-openrouter", "api_key", ""},
		"OPENAI_API_KEY":     {"octogee-openai", "api_key", ""},
		"BRAVE_API_KEY":      {"octogee-brave", "key", centralProject},
		"GITHUB_CLIENT_ID":   {"github-oauth", "client_id", ""},
		"GOOGLE_CLIENT_ID":   {"google-oauth", "client_id", ""},
	}
	// Setup makes these itself and never reads them from the env file.
	bearers := map[string]struct{ secret, key string }{
		"GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN": {"gateway-model-key-issuer", "bearer_token"},
		"SOCIAL_NOTIFICATION_BEARER_TOKEN":      {"social-notification-bearer", "bearer-token"},
	}
	for _, tc := range []struct {
		name, namespace        string
		inManager, inNamespace bool
		want                   string
	}{
		{"Secret Manager wins over a stale env file", "", true, true, "managed"},
		{"the env file seeds an absent secret", "", false, true, "env"},
		{"a custom namespace keeps its own value", "feat-review", true, true, "namespace"},
		{"a new custom namespace starts from Secret Manager", "feat-review", true, false, "managed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			install := newInstallation(t, "test-central", tc.namespace, providerKeys)
			args := []string{"--env=test", "--phase=bootstrap", "--yes"}
			if tc.namespace != "" {
				args = []string{"--env=custom", "--namespace=" + tc.namespace, "--phase=bootstrap", "--yes"}
			}
			stored := func(name string) string {
				if project := fields[name].project; project != "" {
					return project + "/" + name
				}
				return install.target.FirebaseProjectID + "/" + name
			}
			for name, field := range fields {
				if tc.inManager {
					install.manager.secrets[stored(name)] = []secretVersion{{"ENABLED", "managed " + name}}
				}
				if tc.inNamespace {
					if install.cluster.secrets[field.secret] == nil {
						install.cluster.secrets[field.secret] = map[string]string{}
					}
					install.cluster.secrets[field.secret][field.key] = "namespace " + name
				}
			}
			for name, bearer := range bearers {
				if tc.inManager {
					install.manager.secrets[stored(name)] = []secretVersion{{"ENABLED", "managed " + name}}
				}
				if tc.inNamespace {
					install.cluster.secrets[bearer.secret] = map[string]string{bearer.key: "namespace " + name}
				}
			}
			result := install.run(t, "setup-secrets.sh", args...).Succeeded(t)
			for name, bearer := range bearers {
				want := "managed " + name
				if !tc.inManager {
					want = "namespace " + name
				}
				if got, kept := install.cluster.secrets[bearer.secret][bearer.key], install.manager.latest(stored(name)); got != want || kept != want {
					t.Errorf("%s is %q in the namespace and %q in Secret Manager, want %q", name, got, kept, want)
				}
			}
			for name, field := range fields {
				want := tc.want + " " + name
				if tc.want == "env" {
					want = providerKeys[name]
				}
				if got := install.cluster.secrets[field.secret][field.key]; got != want {
					t.Errorf("%s/%s = %q, want %q", field.secret, field.key, got, want)
				}
				if name == "GITHUB_CLIENT_ID" && !tc.inManager {
					continue // The script reads this pair but never stores it.
				}
				kept := "managed " + name
				if !tc.inManager {
					kept = providerKeys[name]
				}
				if got := install.manager.latest(stored(name)); got != kept {
					t.Errorf("Secret Manager holds %q for %s, want %q", got, name, kept)
				}
			}
			result.Never(t, "secrets versions add")
			if tc.namespace == "" {
				if got := read(t, filepath.Join(install.root, ".env.test")); !strings.Contains(got, "ANTHROPIC_API_KEY="+install.manager.latest(stored("ANTHROPIC_API_KEY"))+"\n") {
					t.Errorf("the env file still holds another value:\n%s", got)
				}
			} else if _, found := install.cluster.secrets["platform-state-postgres"]; found {
				t.Error("gave a custom namespace the platform database credentials")
			}
		})
	}
}

func TestSecretSetupRefusals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange  func(*installation, map[string]string)
		args     []string
		target   string
		reason   string
		unwanted string
	}{
		"unreadable Secret Manager": {arrange: func(i *installation, _ map[string]string) { i.manager.fail = "secrets list" }, reason: "ANTHROPIC_API_KEY", unwanted: "octogee-anthropic"},
		"no GitHub pair anywhere":   {arrange: func(_ *installation, env map[string]string) { delete(env, "GITHUB_CLIENT_SECRET") }, reason: "GITHUB_CLIENT_ID and GITHUB_CLIENT_SECRET are required for test-central", unwanted: "github-oauth"},
		"placeholder provider key":  {arrange: func(_ *installation, env map[string]string) { env["OPENROUTER_API_KEY"] = "placeholder" }, reason: "OPENROUTER_API_KEY not found", unwanted: "octogee-openrouter"},
		"another provider's key":    {arrange: func(_ *installation, env map[string]string) { env["META_MODEL_API_KEY"] = "sk-other" }, reason: "META_MODEL_API_KEY is not a Meta Model API key", unwanted: "octogee-meta"},
		"namespace too long":        {args: []string{"--env=custom", "--namespace=" + strings.Repeat("a", 64)}, reason: "Namespace too long (max 63)", unwanted: "gitea-ssh-key"},
		"rejected OpenAI key":       {arrange: func(i *installation, _ map[string]string) { i.openAI = "401" }, reason: "HTTP 401", unwanted: "octogee-openai"},
		"picker shares the client":  {arrange: func(_ *installation, env map[string]string) { env["GOOGLE_PICKER_CLIENT_ID"] = env["GOOGLE_CLIENT_ID"] }, reason: "must be a dedicated browser client", unwanted: "google-oauth"},
		"no database password": {arrange: func(i *installation, _ map[string]string) {
			delete(i.manager.secrets, i.target.CloudSQL.ProjectID+"/"+i.target.CloudSQL.MattermostPasswordSecret)
		}, reason: "not in Secret Manager", unwanted: "mattermost-cloud-sql"},
		"unpersisted signing key": {arrange: func(i *installation, _ map[string]string) { i.manager.fail = "secrets create agent-control-router" }, reason: "Could not persist agent-control-router", unwanted: "agent-control-router"},
		"unpersisted controller key": {arrange: func(i *installation, _ map[string]string) {
			i.manager.fail = "secrets create FLEET_CONTROLLER_PRIVATE_KEY"
		}, reason: "Could not persist Secret Manager secret: FLEET_CONTROLLER_PRIVATE_KEY", unwanted: "octogee-fleet-controller"},
		"another cluster stays selected": {arrange: func(i *installation, _ map[string]string) { i.cluster.pinned = true }, reason: "Wrong kubectl context", unwanted: "gitea-ssh-key"},
		"forbidden cluster write":        {arrange: func(i *installation, _ map[string]string) { i.cluster.fail = "apply" }, reason: "Forbidden", unwanted: "gitea-ssh-key"},
		"West without login clients":     {target: "test-west", args: []string{"--env=test", "--deployment-target=test-west"}, reason: "FIREBASE_AUTH_GOOGLE_CLIENT_ID is required for test-west", unwanted: "connect-state-secret"},
		"target of another environment":  {args: []string{"--env=prod", "--deployment-target=test-central"}, reason: "does not belong to environment", unwanted: "gitea-ssh-key"},
		"unattended production":          {target: "prod-central", args: []string{"--env=prod", "--yes"}, reason: "--yes cannot be used with prod", unwanted: "gitea-ssh-key"},
		"unknown phase":                  {args: []string{"--env=test", "--phase=preflight"}, reason: "--phase must be bootstrap or launch", unwanted: "gitea-ssh-key"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := maps.Clone(providerKeys)
			if tc.target == "" {
				tc.target = "test-central"
			}
			install := newInstallation(t, tc.target, "", env)
			if tc.arrange != nil {
				tc.arrange(install, env)
				write(t, filepath.Join(install.root, install.envFile), envFile(env))
			}
			if tc.args == nil {
				tc.args = []string{"--env=test", "--phase=bootstrap", "--yes"}
			}
			install.run(t, "setup-secrets.sh", tc.args...).Refused(t, tc.reason)
			if got, found := install.cluster.secrets[tc.unwanted]; found {
				t.Errorf("wrote %s: %v", tc.unwanted, got)
			}
		})
	}
}

func TestTestAndProductionUseDifferentGitHubApps(t *testing.T) {
	t.Parallel()
	install := newInstallation(t, "test-central", "", providerKeys)
	write(t, filepath.Join(install.root, ".env"), "GITHUB_CLIENT_ID=github-id\n")
	install.run(t, "setup-secrets.sh", "--env=test", "--phase=bootstrap", "--yes").Refused(t, "must use distinct GitHub OAuth client IDs")
	if len(install.cluster.secrets) != 0 {
		t.Errorf("wrote %v", install.cluster.secrets)
	}
}
