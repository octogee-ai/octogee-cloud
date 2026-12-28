package operator

import (
	"maps"
	"reflect"
	"testing"
)

func TestSecretSetupKeepsCredentialsItCannotRead(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*installation){
		"Secret Manager": func(i *installation) { i.manager.fail = "secrets versions access" },
		"cluster":        func(i *installation) { i.cluster.fail = "get secret" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := maps.Clone(providerKeys)
			for _, name := range []string{"FIREBASE_AUTH_GOOGLE_CLIENT_ID", "FIREBASE_AUTH_GOOGLE_CLIENT_SECRET", "FIREBASE_AUTH_GITHUB_CLIENT_ID", "FIREBASE_AUTH_GITHUB_CLIENT_SECRET"} {
				env[name] = "login " + name
			}
			install := newInstallation(t, "test-west", "", env)
			install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=bootstrap", "--yes").Succeeded(t)
			install.bootstrapServices()
			install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=launch", "--yes").Succeeded(t)
			stored, applied := install.manager.values(), install.cluster.snapshot()
			fail(install)
			install.run(t, "setup-secrets.sh", "--env=test", "--deployment-target=test-west", "--phase=launch", "--yes").Refused(t)
			if after := install.manager.values(); !reflect.DeepEqual(after, stored) {
				for key := range after {
					if after[key] != stored[key] {
						t.Errorf("replaced %s", key)
					}
				}
			}
			for name, data := range install.cluster.snapshot() {
				if !reflect.DeepEqual(data, applied[name]) {
					t.Errorf("replaced the cluster's %s", name)
				}
			}
		})
	}
}
