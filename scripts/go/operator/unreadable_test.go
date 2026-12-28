package operator

import (
	"maps"
	"reflect"
	"testing"
)

// A credential that cannot be read is not an absent one: replacing it would lock the environment out of its own data.
func TestSecretSetupStopsAtACredentialItCannotRead(t *testing.T) {
	t.Parallel()
	env := maps.Clone(providerKeys)
	for _, name := range []string{"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET"} {
		env[name] = "login " + name
	}
	for _, sealed := range []string{
		"agent-control-router-ed25519-test", "byot-sync-internal-ed25519-test", "gitea-admin-password-test", "gitea-api-token-test",
		"connect-state-secret-test", "GATEWAY_MODEL_KEY_ISSUER_BEARER_TOKEN", "SOCIAL_NOTIFICATION_BEARER_TOKEN",
		"FLEET_CONTROLLER_PRIVATE_KEY", "FLEET_CONTROLLER_PUBLIC_KEY", "INVITE_SECRET",
		"cluster gitea-ssh-key", "cluster mattermost-gateway", "cluster gitea-credentials", "cluster octogee-anthropic",
	} {
		t.Run(sealed, func(t *testing.T) {
			t.Parallel()
			install := newInstallation(t, "test-west", "", env)
			install.manager.secrets[install.target.FirebaseProjectID+"/INVITE_SECRET"] = []secretVersion{{"ENABLED", "invite-value"}}
			phase := func(name string) []string {
				return []string{"--env=test", "--deployment-target=test-west", "--phase=" + name, "--yes"}
			}
			install.run(t, "setup-secrets.sh", phase("bootstrap")...).Succeeded(t)
			install.bootstrapServices()
			install.run(t, "setup-secrets.sh", phase("launch")...).Succeeded(t)
			stored, applied := maps.Clone(install.manager.secrets), install.cluster.snapshot()
			install.manager.sealed, install.cluster.sealed = sealed, sealed
			install.run(t, "setup-secrets.sh", phase("bootstrap")...).Refused(t, "Could not read")
			if !reflect.DeepEqual(install.manager.secrets, stored) {
				t.Error("changed Secret Manager")
			}
			if !reflect.DeepEqual(install.cluster.secrets, applied) {
				t.Error("changed the namespace's secrets")
			}
		})
	}
}
