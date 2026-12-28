package operator

import (
	"maps"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// A credential that cannot be read is not an absent one: replacing it would lock the environment out of its own data.
func TestSecretSetupStopsAtACredentialItCannotRead(t *testing.T) {
	t.Parallel()
	env := maps.Clone(providerKeys)
	for _, name := range []string{"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET"} {
		env[name] = "login " + name
	}
	run := func(install *installation, phase string) scripttest.Result {
		return install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase="+phase, "--yes")
	}
	complete := newInstallation(t, "test-west", "", env)
	complete.manager.secrets[complete.target.FirebaseProjectID+"/INVITE_SECRET"] = []secretVersion{{"ENABLED", "invite-value"}}
	run(complete, "bootstrap").Succeeded(t)
	complete.bootstrapServices()
	run(complete, "launch").Succeeded(t)
	for _, sealed := range []string{
		"agent-control-router-ed25519-test", "byot-sync-internal-ed25519-test", "gitea-admin-password-test", "gitea-api-token-test",
		"connect-state-secret-test", "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", "SOCIAL_NOTIFICATION_BEARER_TOKEN",
		"FLEET_CONTROLLER_PRIVATE_KEY", "FLEET_CONTROLLER_PUBLIC_KEY", "INVITE_SECRET",
		"cluster gitea-ssh-key", "cluster mattermost-gateway", "cluster gitea-credentials", "cluster octogee-anthropic",
	} {
		install := newInstallation(t, "test-west", "", env)
		install.manager.secrets, install.cluster.secrets = maps.Clone(complete.manager.secrets), complete.cluster.snapshot()
		install.manager.sealed, install.cluster.sealed = sealed, sealed
		run(install, "bootstrap").Refused(t, "Could not read")
		if !reflect.DeepEqual(install.manager.secrets, complete.manager.secrets) {
			t.Errorf("changed Secret Manager when it could not read %s", sealed)
		}
		if !reflect.DeepEqual(install.cluster.secrets, complete.cluster.secrets) {
			t.Errorf("changed the namespace when it could not read %s", sealed)
		}
	}
}
