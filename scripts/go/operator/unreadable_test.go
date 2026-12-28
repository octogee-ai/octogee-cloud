package operator

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func withLogins() map[string]string {
	env := maps.Clone(providerKeys)
	for _, name := range []string{"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET"} {
		env[name] = "login " + name
	}
	return env
}

// A credential that cannot be read is not an absent one: replacing it would lock the environment out of its own data.
func TestSecretSetupStopsAtACredentialItCannotRead(t *testing.T) {
	t.Parallel()
	env := withLogins()
	run := func(t *testing.T, install *installation, phase string) scripttest.Result {
		return install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase="+phase, "--yes")
	}
	complete := newInstallation(t, "test-west", "", env)
	complete.manager.secrets[complete.target.FirebaseProjectID+"/INVITE_SECRET"] = []secretVersion{{"ENABLED", "invite-value"}}
	run(t, complete, "bootstrap").Succeeded(t)
	complete.bootstrapServices()
	run(t, complete, "launch").Succeeded(t)
	for _, sealed := range []string{
		"agent-control-router-ed25519-test", "gitea-admin-password-test", "gitea-api-token-test", "SOCIAL_NOTIFICATION_BEARER_TOKEN",
		"FLEET_CONTROLLER_PRIVATE_KEY", "INVITE_SECRET", "cluster gitea-ssh-key", "cluster gitea-credentials", "cluster octogee-anthropic",
	} {
		t.Run(sealed, func(t *testing.T) {
			t.Parallel()
			install := newInstallation(t, "test-west", "", env)
			install.manager.secrets, install.cluster.secrets = maps.Clone(complete.manager.secrets), complete.cluster.snapshot()
			install.manager.sealed, install.cluster.sealed = sealed, sealed
			run(t, install, "bootstrap").Refused(t, "Could not read")
			if !reflect.DeepEqual(install.manager.secrets, complete.manager.secrets) {
				t.Error("changed Secret Manager")
			}
			if !reflect.DeepEqual(install.cluster.secrets, complete.cluster.secrets) {
				t.Error("changed the secrets of the namespace")
			}
		})
	}
}

const secretHook = `SECRET_SETUP_STEPS+=(setup_example)
SECRET_COMPLETENESS_STEPS+=(example_rows)
setup_example() {
  declare -F info warn fail ksecret ksecret_key sm_get sync_secret_manager_value read_authoritative_secret_manager_value \
    resolve_environment_secret_value configured_secret_value save_env_file_value >/dev/null || fail "a function of the hook interface is gone"
  local stored managed absent
  stored="$(ksecret_key example-key signing-key)"
  managed="$(sm_get EXAMPLE_KEY "$FIREBASE_PROJECT")"
  absent="$(ksecret_key example-absent signing-key)"
  absent+="$(sm_get EXAMPLE_ABSENT "$FIREBASE_PROJECT")"
  ksecret example-copy --from-literal=stored="$stored" --from-literal=managed="$managed" --from-literal=absent="$absent"
}
example_rows() { completeness_row "example-key / signing-key" set launch; }
`

func TestSecretHookReadsStoredValues(t *testing.T) {
	t.Parallel()
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	for _, sealed := range []string{"", "cluster example-key", "EXAMPLE_KEY"} {
		t.Run("sealed "+sealed, func(t *testing.T) {
			t.Parallel()
			install := newInstallation(t, "test-west", "", withLogins())
			install.root = checkout(t, map[string]string{install.envFile: envFile(withLogins()), "deployment-targets.json": string(targets), "scripts/example/secrets.sh": secretHook})
			install.cluster.secrets["example-key"] = map[string]string{"signing-key": "stored value"}
			install.manager.secrets[install.target.FirebaseProjectID+"/EXAMPLE_KEY"] = []secretVersion{{"ENABLED", "managed value"}}
			install.manager.secrets[install.target.FirebaseProjectID+"/INVITE_SECRET"] = []secretVersion{{"ENABLED", "invite-value"}}
			install.manager.sealed, install.cluster.sealed = sealed, sealed
			result := install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=bootstrap", "--yes")
			copied := install.cluster.secrets["example-copy"]
			if sealed != "" {
				result.Refused(t, "Could not read")
				if copied != nil {
					t.Errorf("the hook went on and wrote %v", copied)
				}
				return
			}
			if !strings.Contains(result.Succeeded(t).Stdout, "example-key / signing-key") {
				t.Error("the summary lacks the row of the hook")
			}
			if want := map[string]string{"stored": "stored value", "managed": "managed value", "absent": ""}; !reflect.DeepEqual(copied, want) {
				t.Errorf("the hook read %v, want %v", copied, want)
			}
		})
	}
}
