// Package namespace_test checks the operator boundary before Helm or Terraform
// may recreate a namespace. Only fixture commands see the synthetic DSNs.
package namespace_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const target = `
octogee_load_deployment_target() {
 TARGET_CLUSTER_PROJECT=demo TARGET_CLOUD_SQL_PROJECT=demo TARGET_CLOUD_SQL_INSTANCE=pg
 TARGET_CLOUD_SQL_MATTERMOST_PASSWORD_SECRET=mm TARGET_CLOUD_SQL_GITEA_PASSWORD_SECRET=git
 TARGET_CLUSTER_NAME=cluster TARGET_KUBE_CONTEXT=local-test TARGET_FIREBASE_PROJECT=demo-fixture
 TARGET_ENVIRONMENT=test TARGET_REGION=us-central1 TARGET_ID=test-central TARGET_CLOUD_SQL_CONNECTION=demo:us-central1:pg
}
octogee_deployment_target_field() {
 [[ "$1" == --environment=test && "$2" == namespace ]] || exit 10
 echo shared-test
}
`

const tool = `#!/bin/bash
set -eu
name=$(basename "$0")
echo "$name $*" >> "$HOME/trace"
case "$name $*" in
 "gcloud secrets versions access "*" --project=demo") echo "NOT_FOUND: no database password" >&2; exit 1 ;;
 "gcloud secrets versions access "*)
  [[ "$#" == 6 && "$6" == --project=demo-fixture ]] || exit 11
  case "$*" in
   *admin-dsn*) key=admin ;;
   *client-dsn*) key=client ;;
   *) exit 1 ;;
  esac
  [[ "$key" != "$MISSING" ]] || exit 9
  [[ "empty-$key" != "$MISSING" ]] || exit 0
  printf 'postgres://192.0.2.7/%s-fixture' "$key" ;;
 "kubectl config current-context") echo local-test ;;
 "kubectl get namespace"*|"helm status"*) exit 1 ;;
 "terraform "*) exit 42 ;;
 "kubectl "*"create secret "*)
  for arg do
   case "$arg" in
    --from-file=*)
     path=${arg#--from-file=*=}
     [[ $(ls -ld "$path") == -rw-------* ]] || exit 20
     pair=${arg#--from-file=}
     printf '%s=' "${pair%%=*}"
     cat "$path"; echo ;;
   esac
  done ;;
 "kubectl "*"apply -f -") cat > "$HOME/applied" ;;
esac
`

func run(t *testing.T, namespace, missing string) (int, string, string) {
	t.Helper()
	root := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, body string) {
		path := filepath.Join(root, name)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0700))
	}
	for _, name := range []string{"scripts/provision-namespace.sh", "scripts/lib/agent-store-postgres-secret.sh", "scripts/lib/stored-credentials.sh"} {
		src, err := os.ReadFile(filepath.Join("../../../..", name))
		check(err)
		write(name, string(src))
	}
	write("scripts/lib/deployment-target.sh", target)
	write("scripts/distribution/render-release-helm-values.sh", "#!/bin/sh\necho '{}'\n")
	for _, name := range strings.Fields("gcloud kubectl helm terraform psql sleep cloud-sql-proxy") {
		write("bin/"+name, tool)
	}
	// macOS mktemp ignores TMPDIR, which would hide a retained DSN from this test.
	write("bin/mktemp", "#!/bin/sh\n[ \"$*\" = -d ] && exec /usr/bin/mktemp -d \"$TMPDIR/dsn.XXXXXX\"\nexec /usr/bin/mktemp \"$@\"\n")
	if namespace != "" {
		// Only namespace preflight derives a CIDR. Keep the standalone
		// materialization test independent of the Node installation.
		if node, err := exec.LookPath("node"); err == nil {
			check(os.Symlink(node, root+"/bin/node"))
		} else {
			write("bin/node", `#!/bin/bash
set -eu
[[ $# == 3 && $1 == --input-type=module && $2 == - && $(cat "$3") == postgres://192.0.2.7/client-fixture ]]
cat >/dev/null
echo 192.0.2.7/32
`)
		}
	}
	check(os.MkdirAll(root+"/terraform/environments/custom", 0700))
	check(os.Mkdir(root+"/private", 0700))
	write("trace", "")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args := []string{"scripts/provision-namespace.sh", namespace, "--sha=" + strings.Repeat("a", 40), "--yes"}
	if namespace == "" {
		args = []string{"-c", "source scripts/lib/agent-store-postgres-secret.sh; materialize_agent_store_postgres_secret demo-fixture feat-demo local-test"}
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", args...)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + root + "/bin:/usr/bin:/bin", "HOME=" + root, "TMPDIR=" + root + "/private", "MISSING=" + missing}
	output, err := cmd.CombinedOutput()
	check(ctx.Err())
	if err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	read := func(name string) string { data, err := os.ReadFile(root + "/" + name); check(err); return string(data) }
	calls := read("trace")
	entries, err := os.ReadDir(root + "/private")
	check(err)
	if len(entries) > 0 || strings.Contains(calls+string(output), "192.0.2.7") {
		t.Fatalf("DSN retained or exposed with missing input %q", missing)
	}
	if namespace == "" {
		if missing == "" {
			applied := read("applied")
			if applied != "admin-dsn=postgres://192.0.2.7/admin-fixture\nclient-dsn=postgres://192.0.2.7/client-fixture\n" {
				t.Fatal("did not deliver both private inputs")
			}
		} else if strings.Contains(calls, "kubectl ") {
			t.Fatal("changed Kubernetes with incomplete input")
		}
	}
	return cmd.ProcessState.ExitCode(), calls, string(output)
}

func TestPrivateMaterialization(t *testing.T) {
	for _, missing := range []string{"admin", "client", "empty-admin", "empty-client", ""} {
		code, calls, out := run(t, "", missing)
		if (code == 0) != (missing == "") || code == 0 && !strings.Contains(calls, "kubectl --context=local-test -n feat-demo apply -f -") {
			t.Fatalf("missing %q: %d %s %s", missing, code, calls, out)
		}
	}
}

func TestNamespacePreflight(t *testing.T) {
	for _, name := range []string{"shared-test", "shared-test-west"} {
		code, calls, out := run(t, name, "")
		if code != 1 || calls != "" || !strings.Contains(out, "NAMESPACE '"+name+"' IS A SHARED TEST ENV") {
			t.Fatalf("shared namespace %s: %s %s", name, calls, out)
		}
	}
	for _, missing := range []string{"admin", "client", "empty-admin", "empty-client", ""} {
		code, calls, out := run(t, "feat-demo", missing)
		index := func(key string) int {
			return strings.Index(calls, "--secret=agent-store-postgres-feat-demo-"+key+"-dsn --project=demo-fixture")
		}
		admin, client, helm := index("admin"), index("client"), strings.Index(calls, "helm status")
		if admin < 0 || !strings.HasSuffix(missing, "admin") && client <= admin {
			t.Fatalf("wrong secret lookup: %s %s", calls, out)
		}
		if missing == "" {
			if code != 42 || helm <= client || !strings.Contains(calls, "terraform init") {
				t.Fatalf("unexpected recreation order: %s %s", calls, out)
			}
		} else if code == 0 || !strings.Contains(out, "before recreating this namespace") || helm >= 0 || strings.Contains(calls, " delete ") || strings.Contains(calls, "terraform ") {
			t.Fatalf("missing %q: %s %s", missing, calls, out)
		}
	}
}
