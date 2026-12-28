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
