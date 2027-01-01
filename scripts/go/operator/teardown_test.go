package operator

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
	"gopkg.in/yaml.v3"
)

// live is an installed environment: what teardown-env.sh reads and what it removes.
type live struct {
	root      string
	target    deploymentTarget
	selected  string
	workloads map[string]string
	running   map[string]bool
	releases  []string
	accounts  map[string]bool
	secrets   map[string]bool
	volumes   map[string]string
	databases map[string]string
	keys      map[string]bool
	functions map[string]string
	objects   bool
	documents bool
	manifests []string
	fail      string
	ignored   string
	reports   map[string]string
	tools     tools
	path      string
	passwords map[string]string
}

const extension = `
ENV_TEARDOWN_FULL_PREFLIGHT+=(before)
ENV_TEARDOWN_FULL_STEPS+=(after)
ENV_REBUILD_STEPS_AFTER_ROLLOUT+=(rolled)
ENV_REBUILD_STEPS_AFTER_DEPLOY+=(deployed)
ENV_TEARDOWN_PRESERVED_FUNCTIONS+=(onAlert)
before() { product preflight; }
after() { product cleanup; }
rolled() { echo "product step after the rollout"; }
deployed() { echo "product step after the deploy"; }
`

func names(list ...string) map[string]bool {
	found := map[string]bool{}
	for _, name := range list {
		found[name] = true
	}
	return found
}

func newLive(t *testing.T) *live {
	t.Helper()
	at := target(t, "test-central")
	l := &live{
		root: checkout(t, map[string]string{"scripts/product/env.sh": extension}), target: at, selected: "another-cluster",
		workloads: map[string]string{"mattermost": "app=mattermost", "octogee-gitea": "app.kubernetes.io/name=gitea", "glm-controller": "app=glm-controller", "octogee-api": "app=octogee-api", "llm-broker": "app=llm-broker"},
		running:   names("mattermost", "octogee-gitea", "glm-controller", "octogee-api", "llm-broker", "platform-state-migrate"),
		releases:  []string{"octogee-gw-shared-1", "octogee-gw-alice"},
		accounts:  names("default", "octogee-api", "octogee-gw-shared-1", "octogee-gw-alice"),
		secrets:   names("gateway-model-key-issuer", "gateway-model-key-alice", "gateway-auth-token-alice", "gitea-token", "gitea-credentials"),
		volumes:   map[string]string{"mattermost-data": "bound", "gitea-shared-storage": "bound"},
		databases: map[string]string{"mattermost_test": "mattermost", "gitea_test": "gitea", "platform": "cloudsqlsuperuser", at.CloudSQL.AgentStoreDatabase: "agents"},
		keys:      names("byok-alice-openai", "byok-bob-openai", "ANTHROPIC_API_KEY", "gitea-api-token-test"),
		functions: map[string]string{"onSignup": "GEN_2", "legacyTrigger": "GEN_1", "octogee-chat-proxy": "GEN_2", "onAlert": "GEN_2"},
		objects:   true, documents: true, reports: map[string]string{},
	}
	l.tools = tools{"go": targettest.Go(t)}
	for name, answer := range map[string]func(call) reply{
		"gcloud": l.gcloud(t), "kubectl": l.kubectl(t), "helm": l.helm(t), "firebase": l.firebase(t),
		"product": func(call) reply { return reply{} }, "sleep": func(call) reply { return reply{} },
	} {
		l.tools[name] = func(c call) reply {
			switch line := step(c); {
			case l.fail != "" && strings.HasPrefix(line, l.fail):
				return scripttest.Fail("injected failure")
			case l.ignored != "" && strings.HasPrefix(line, l.ignored):
				return reply{}
			}
			return answer(c)
		}
	}
	return l
}

var changing = regexp.MustCompile(`-\d{2,}\b|=/\S*/`)

// step names a call without the random number of a job and the path of a temporary checkout.
func step(c call) string { return changing.ReplaceAllString(c.String(), "") }

func (l *live) run(t *testing.T, stdin string, args ...string) scripttest.Result {
	t.Helper()
	return scripttest.Script{Path: filepath.Join(l.root, "scripts/teardown-env.sh"), Args: append([]string{"--env=test"}, args...), Stdin: stdin, Dir: l.root,
		Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": scripttest.Path("scripts/go/testdata/deployment-targets.json"), "PATH": cmp.Or(l.path, os.Getenv("PATH"))}, Tools: l.tools}.Run(t)
}

func (l *live) kubectl(t *testing.T) func(call) reply {
	list := func(found map[string]bool, kind string) reply {
		var out strings.Builder
		for _, name := range slices.Sorted(maps.Keys(found)) {
			if found[name] {
				out.WriteString(kind + name + "\n")
			}
		}
		return scripttest.Out(out.String())
	}
	return func(c call) reply {
		words := c.Operands("--context", "-n", "-l", "-o", "-f", "-p", "-c", "--timeout")
		line, selector := strings.Join(words, " "), c.Flag("-l")
		switch {
		case strings.HasPrefix(line, "config use-context "):
			l.selected = words[2]
			return reply{}
		case line == "config current-context":
			current := l.selected
			l.selected = "chosen-in-another-shell"
			return scripttest.Out(current + "\n")
		case c.Flag("--context") != l.target.context():
			t.Errorf("reached cluster %q: %s", cmp.Or(c.Flag("--context"), l.selected), c)
			return scripttest.Fail("unexpected cluster")
		case !strings.HasPrefix(line, "apply") && c.Flag("-n") != l.target.Namespace:
			t.Errorf("reached namespace %q: %s", c.Flag("-n"), c)
		}
		selected := map[string]bool{}
		for name, label := range l.workloads {
			_, value, _ := strings.Cut(label, "=")
			if selector == label || strings.HasPrefix(selector, "app in (") && slices.Contains(strings.Split(strings.TrimSuffix(selector[len("app in ("):], ")"), ","), value) {
				selected[name] = true
			}
		}
		pods := map[string]bool{}
		for name := range l.running {
			pods[name] = l.running[name] && (selected[name] || strings.Contains(selector, name))
		}
		switch {
		case strings.HasPrefix(line, "get serviceaccount octogee-api"):
			return scripttest.Out(labelAt(map[string]string{"iam.gke.io/gcp-service-account": "api@example.iam.gserviceaccount.com"}, c.Flag("-o")))
		case line == "get serviceaccounts":
			return list(l.accounts, "")
		case line == "get secrets":
			return list(l.secrets, "")
		case strings.HasPrefix(line, "get secret "):
			return list(map[string]bool{words[2]: l.secrets[words[2]]}, "secret/")
		case line == "get deployment,statefulset", line == "get deployment":
			return list(selected, "deployment.apps/")
		case line == "get deployment/glm-controller":
			return scripttest.Out("deployment.apps/glm-controller\n")
		case line == "get cronjob":
			return scripttest.Out("cronjob.batch/platform-state-expiry\n")
		case line == "get pods":
			return list(pods, "pod/")
		case strings.HasPrefix(line, "get pvc "):
			return list(map[string]bool{words[2]: l.volumes[words[2]] != ""}, "persistentvolumeclaim/")
		case strings.HasPrefix(line, "get job/"):
			return scripttest.Out(cmp.Or(l.reports["job"], "Complete "))
		case strings.HasPrefix(line, "scale deployment/"):
			l.running[strings.TrimPrefix(words[1], "deployment/")] = false
		case line == "delete pod" && strings.Contains(selector, "platform-state-migrate"):
			l.running["platform-state-migrate"] = false
		case line == "wait pod" && slices.Contains(slices.Collect(maps.Values(pods)), true):
			return scripttest.Fail("timed out waiting for the condition")
		case strings.HasPrefix(line, "wait pvc/"):
			delete(l.volumes, strings.TrimPrefix(words[1], "pvc/"))
		case strings.HasPrefix(line, "delete pvc "):
			l.volumes[words[2]] = "terminating"
		case strings.HasPrefix(line, "delete serviceaccount "):
			delete(l.accounts, words[2])
		case strings.HasPrefix(line, "delete secret "):
			delete(l.secrets, words[2])
		case line == "apply":
			l.manifests = append(l.manifests, c.Stdin)
		case strings.HasPrefix(line, "logs job/octogee-agent-store-reset"):
			return scripttest.Out("OCTOGEE_AGENT_STORE_RESET=" + cmp.Or(l.reports["agent store"], l.target.CloudSQL.AgentStoreDatabase) + "\n")
		case strings.HasPrefix(line, "logs job/octogee-sql-reset-"):
			owner, _, _ := strings.Cut(strings.TrimPrefix(words[1], "job/octogee-sql-reset-"), "-")
			found := cmp.Or(l.databases[owner+"_test"], owner)
			if found == owner {
				l.databases[owner+"_test"] = owner
				l.databases[owner+"_test reset"] = "yes"
			}
			return scripttest.Out("OCTOGEE_DATABASE_OWNER=" + found + "\n")
		case strings.HasPrefix(line, "create configmap "), strings.HasPrefix(line, "patch cronjob/"), strings.HasPrefix(line, "delete "), strings.HasPrefix(line, "wait "), strings.HasPrefix(line, "logs "):
		default:
			t.Errorf("unexpected kubectl call: %s", c)
		}
		return reply{}
	}
}

func (l *live) helm(t *testing.T) func(call) reply {
	return func(c call) reply {
		if c.Flag("--kube-context") != l.target.context() || c.Flag("-n") != l.target.Namespace {
			t.Errorf("reached another release: %s", c)
		}
		switch c.Args[0] {
		case "list":
			from, _ := strconv.Atoi(c.Flag("--offset"))
			size, _ := strconv.Atoi(c.Flag("--max"))
			page := l.releases[min(from, len(l.releases)):min(from+min(size, 256), len(l.releases))]
			return scripttest.Out(strings.Join(page, "\n"))
		case "uninstall":
			l.releases = slices.DeleteFunc(l.releases, func(name string) bool { return name == c.Args[1] })
			if c.Args[1] == "octogee" {
				clear(l.workloads)
			}
		}
		return reply{}
	}
}

func (l *live) firebase(t *testing.T) func(call) reply {
	return func(c call) reply {
		if c.Flag("--project") != l.target.FirebaseProjectID {
			t.Errorf("reached another project: %s", c)
		}
		if c.Has("firestore:delete") {
			l.documents = false
		}
		return reply{}
	}
}

func (l *live) gcloud(t *testing.T) func(call) reply {
	sql := l.target.CloudSQL
	return func(c call) reply {
		words := c.Operands()
		line := strings.Join(words, " ")
		if want := map[bool]string{true: sql.ProjectID, false: l.target.FirebaseProjectID}[words[0] == "sql"]; words[0] != "container" && c.Flag("--project") != want {
			t.Errorf("reached project %q, want %q: %s", c.Flag("--project"), want, c)
		}
		absent := scripttest.Fail("NOT_FOUND")
		name := words[len(words)-1]
		if strings.HasPrefix(line, "sql databases ") {
			if want := map[bool]string{true: sql.PlatformStateInstance, false: sql.Instance}[name == "platform"]; c.Flag("--instance") != want {
				t.Errorf("reached instance %q: %s", c.Flag("--instance"), c)
			}
		}
		switch {
		case strings.HasPrefix(line, "container clusters get-credentials "), strings.HasPrefix(line, "storage buckets describe "):
			return reply{}
		case strings.HasPrefix(line, "sql instances describe "):
			return scripttest.Out(cmp.Or(l.reports["addresses"], "PRIVATE") + "\n")
		case line == "secrets versions access latest":
			if value := l.passwords[c.Flag("--secret")]; value != "" {
				return scripttest.Out(value)
			}
			return absent
		case strings.HasPrefix(line, "sql databases describe "):
			if l.databases[name] == "" {
				return absent
			}
			return scripttest.Out(cmp.Or(l.reports["described "+name], name) + "\n")
		case strings.HasPrefix(line, "sql databases delete "):
			delete(l.databases, name)
			return reply{}
		case strings.HasPrefix(line, "sql databases create "):
			l.databases[name], l.databases[name+" reset"] = "cloudsqlsuperuser", "yes"
			return reply{}
		case line == "secrets list":
			var found []string
			for _, key := range slices.Sorted(maps.Keys(l.keys)) {
				if strings.HasPrefix(key, "byok-") {
					found = append(found, key)
				}
			}
			return scripttest.Out(strings.Join(found, "\n"))
		case strings.HasPrefix(line, "secrets describe "):
			if !l.keys[name] {
				return absent
			}
			return scripttest.Out(name + "\n")
		case strings.HasPrefix(line, "secrets delete "):
			delete(l.keys, name)
			return reply{}
		case line == "functions list":
			var rows strings.Builder
			for _, name := range slices.Sorted(maps.Keys(l.functions)) {
				fmt.Fprintf(&rows, "%s,%s\n", name, l.functions[name])
			}
			return scripttest.Out(rows.String())
		case strings.HasPrefix(line, "functions delete "):
			delete(l.functions, name)
			return reply{}
		case strings.HasPrefix(line, "storage ls "):
			if !l.objects {
				return scripttest.Fail("ERROR: (gcloud.storage.ls) One or more URLs matched no objects.")
			}
			return scripttest.Out("gs://bucket/object#2\ngs://bucket/object#1\n")
		case strings.HasPrefix(line, "storage rm "):
			l.objects = false
			return reply{}
		}
		t.Errorf("unexpected gcloud call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

// changes lists the calls that remove or alter something, in order.
func changes(result scripttest.Result) []string {
	var found []string
	for _, c := range result.Calls {
		line := step(c)
		for _, verb := range []string{" delete", "uninstall", " scale ", " patch ", " apply ", " create ", " rm ", "product cleanup"} {
			if strings.Contains(line, verb) && !strings.Contains(line, "--for=delete") {
				found = append(found, line)
				break
			}
		}
	}
	return found
}

func TestFullTeardownResetsEverythingInOrder(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	for i := range 260 {
		l.releases = append(l.releases, fmt.Sprintf("octogee-gw-user%d", i))
	}
	result := l.run(t, "", "--full", "--yes").Succeeded(t)
	result.Ordered(t,
		"product preflight", "storage buckets describe", "firestore:databases:get", "delete pvc",
		"scale deployment/glm-controller", "helm uninstall octogee-gw-alice", "helm uninstall octogee-gw-user259", "delete serviceaccount octogee-gw-alice", "delete secret gateway-auth-token-alice",
		"scale deployment/", "patch cronjob/platform-state-expiry", "logs job/octogee-agent-store-reset", "sql databases delete platform", "sql databases create platform",
		"scale deployment/mattermost", "scale deployment/octogee-gitea", "logs job/octogee-sql-reset-mattermost", "delete secret gitea-token", "secrets delete gitea-api-token-test", "logs job/octogee-sql-reset-gitea",
		"helm uninstall octogee ", "secrets delete byok-", "functions delete", "storage rm --all-versions", "firestore:delete --all-collections", "product cleanup")
	for _, name := range []string{"mattermost_test", "gitea_test", "platform"} {
		if l.databases[name+" reset"] == "" {
			t.Errorf("kept the data of %s", name)
		}
	}
	if len(l.releases)+len(l.volumes) > 0 || l.objects || l.documents {
		t.Errorf("left releases %v, volumes %v, objects %t, documents %t", l.releases, l.volumes, l.objects, l.documents)
	}
	for kind, kept := range map[string][2]map[string]bool{
		"service accounts": {l.accounts, names("default", "octogee-api")},
		"secrets":          {l.secrets, names("gateway-model-key-issuer", "gitea-credentials")},
		"stored keys":      {l.keys, names("ANTHROPIC_API_KEY")},
	} {
		if !maps.Equal(kept[0], kept[1]) {
			t.Errorf("%s left: %v, want %v", kind, kept[0], kept[1])
		}
	}
	if len(l.functions) != 2 || l.functions["octogee-chat-proxy"] == "" || l.functions["onAlert"] == "" {
		t.Errorf("functions left: %v", l.functions)
	}
	for _, owned := range []string{"mattermost_test", "gitea_test"} {
		result.Never(t, "sql databases delete "+owned)
	}
	next := 0
	for _, printed := range []string{"setup-cloud-sql.sh --target=test-central", "--phase=bootstrap", "render-release-helm-values.sh", "|| exit 1", "helm upgrade --install octogee", "rollout status deployment/octogee-gitea",
		"setup-mattermost.sh", "setup-gitea.sh", "--phase=launch", "-l 'app!=octogee-gateway'", "product step after the rollout", "ci:deploy", "product step after the deploy", "verify-env.sh"} {
		if printed == "render-release-helm-values.sh" {
			next = 0
		}
		at := strings.Index(result.Stdout[next:], printed)
		if at < 0 {
			t.Fatalf("the rebuild steps lack %q after:\n%s", printed, result.Stdout[:next])
		}
		next += at
	}
	upgradesOnlyWithTargetValues(t, result.Stdout, "test-central", l.target.context(), 2)
}

func TestOrdinaryTeardownKeepsData(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ args, stdin string }{"unattended": {args: "--yes"}, "confirmed": {stdin: "y\n"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			result := l.run(t, tc.stdin, strings.Fields(tc.args)...).Succeeded(t)
			result.Ordered(t, "helm uninstall octogee-gw-alice", "helm uninstall octogee ")
			for _, change := range changes(result) {
				if !strings.HasPrefix(change, "helm uninstall ") && !strings.Contains(change, "--all") {
					t.Errorf("changed more than the releases: %s", change)
				}
			}
		})
	}
}

func TestFullTeardownRefusesBeforeItRemovesAnything(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args, stdin, fail string
		arrange           func(*live)
		reason            string
		declined          bool
	}{
		"unattended production":         {args: "--env=prod --full --yes", reason: "cannot be used with prod"},
		"production without the phrase": {args: "--env=prod --full", stdin: "yes\n", reason: "Cancelled"},
		"another environment's target":  {args: "--full --yes --deployment-target=prod-central", reason: "does not belong to environment 'test'"},
		"unknown flag":                  {args: "--full --yes --everything", reason: "Unknown arg: --everything"},
		"resume without full":           {args: "--resume --yes", reason: "--resume only applies to --full"},
		"declined":                      {args: "--full", stdin: "n\n", declined: true},
		"storage unreachable":           {args: "--full --yes", fail: "gcloud storage buckets describe", reason: "nothing has been torn down"},
		"Firebase login expired":        {args: "--full --yes", fail: "firebase firestore:databases:get", reason: "nothing has been torn down"},
		"extension preflight":           {args: "--full --yes", fail: "product preflight", reason: "injected failure"},
		"database instance unreadable":  {args: "--full --yes", fail: "gcloud sql instances describe", reason: "Cloud SQL instance inspection failed"},
		"workloads unreadable":          {args: "--full --yes", fail: "kubectl get deployment,statefulset", reason: "could not inspect SQL writer workloads"},
		"applications already gone":     {args: "--full --yes", arrange: func(l *live) { clear(l.workloads) }, reason: "rerun with --resume"},
		"public address, no password":   {args: "--full --yes", arrange: func(l *live) { l.public(t); delete(l.passwords, "gitea-db-password") }, reason: "gitea-db-password: absent"},
		"public address, unreadable":    {args: "--full --yes", arrange: func(l *live) { l.public(t); l.fail = "gcloud secrets versions access" }, reason: "read failed (gcloud auth or network)"},
		"public address, port in use": {args: "--full --yes", arrange: func(l *live) {
			l.public(t)
			l.tools["lsof"] = func(call) reply { return scripttest.Out("COMMAND PID\nold-proxy 42\n") }
		}, reason: "already in use by: old-proxy(42)"},
		"public address, no route":     {args: "--full --yes", arrange: func(l *live) { l.public(t); l.tools["nc"] = func(call) reply { return scripttest.Fail("") } }, reason: "cloud-sql-proxy didn't come up"},
		"public address, old password": {args: "--full --yes", arrange: func(l *live) { l.public(t); l.passwords[l.target.CloudSQL.GiteaPasswordSecret] = "old" }, reason: "Authentication failed for 'gitea' user"},
		"public address, unreachable":  {args: "--full --yes", arrange: func(l *live) { l.public(t); l.reports["psql"] = "connection to server failed" }, reason: "a transport/config failure, not a credential mismatch"},
		"public address, already gone": {args: "--full --yes", arrange: func(l *live) { l.public(t); clear(l.workloads) }, reason: "octogee-api is not installed"},
		"resume of a running platform": {args: "--full --yes --resume", reason: "rerun without --resume"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.fail = tc.fail
			if tc.arrange != nil {
				tc.arrange(l)
			}
			result := l.run(t, tc.stdin, strings.Fields(tc.args)...)
			if tc.declined {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			if changed := changes(result); len(changed) > 0 {
				t.Errorf("removed something before it refused:\n%s", strings.Join(changed, "\n"))
			}
		})
	}
}

func TestResumedTeardownFinishesTheWipes(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	clear(l.workloads)
	result := l.run(t, "", "--full", "--yes", "--resume").Succeeded(t)
	for _, database := range []string{"sql databases", "apply", "configmap"} {
		result.Never(t, database)
	}
	if l.objects || l.documents || len(l.volumes) > 0 {
		t.Error("left data behind")
	}
}

// A step that fails must stop the run, because a later step may destroy what the earlier one would have saved.
func TestTeardownStopsAtTheFirstFailure(t *testing.T) {
	t.Parallel()
	complete := newLive(t).run(t, "", "--full", "--yes").Succeeded(t)
	tried := map[string]bool{}
	for _, c := range complete.Calls {
		failing := step(c)
		if tried[failing] || c.Tool == "go" || c.Has("config") || c.Has("--all") || c.Has("uninstall octogee") {
			continue
		}
		tried[failing] = true
		t.Run(failing, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.fail = failing
			result := l.run(t, "", "--full", "--yes").Refused(t)
			at := slices.IndexFunc(result.Calls, func(c call) bool { return strings.HasPrefix(step(c), failing) })
			result.Calls = result.Calls[at+1:]
			for _, change := range changes(result) {
				if !strings.HasPrefix(change, "kubectl delete job octogee-") && !strings.HasPrefix(change, "kubectl delete configmap octogee-") {
					t.Errorf("went on with %s", change)
				}
			}
		})
	}
	if len(tried) < 40 {
		t.Errorf("tried only %d steps", len(tried))
	}
}

func TestTeardownChecksWhatItWasTold(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ignored string
		arrange func(*live)
		reason  string
	}{
		"gateway release stays":     {ignored: "helm uninstall octogee-gw-alice", reason: "gateway Helm releases remain after uninstall: octogee-gw-alice"},
		"gateway identity stays":    {ignored: "kubectl delete serviceaccount octogee-gw-alice", reason: "ServiceAccounts remain after cleanup: octogee-gw-alice"},
		"gateway key stays":         {ignored: "kubectl delete secret gateway-auth-token-alice", reason: "Secrets remain after cleanup: gateway-auth-token-alice"},
		"controller keeps running":  {ignored: "kubectl scale deployment/glm-controller", reason: "glm-controller pods did not terminate"},
		"broker keeps running":      {ignored: "kubectl scale deployment/llm-broker", reason: "platform state writer pods did not terminate"},
		"Gitea keeps running":       {ignored: "kubectl scale deployment/octogee-gitea", reason: "app.kubernetes.io/name=gitea) did not terminate"},
		"Gitea token stays":         {ignored: "kubectl delete secret gitea-token", reason: "gitea-token remains after cleanup"},
		"stored Gitea token stays":  {ignored: "gcloud secrets delete gitea-api-token-test", reason: "gitea-api-token-test remains after cleanup"},
		"volume stays":              {ignored: "kubectl wait --for=delete pvc/mattermost-data", reason: "PVC mattermost-data still exists"},
		"objects stay":              {ignored: "gcloud storage rm", reason: "still contains object generations"},
		"another platform database": {arrange: func(l *live) { l.reports["described platform"] = "other" }, reason: "verification returned 'other' for platform"},
		"another agent store":       {arrange: func(l *live) { l.reports["agent store"] = "agents_other" }, reason: "agent store reset reported 'agents_other'"},
		"a failed job":              {arrange: func(l *live) { l.reports["job"] = "FailureTarget Failed " }, reason: "agent store reset job failed"},
		"another database owner":    {arrange: func(l *live) { l.databases["mattermost_test"] = "legacy-owner" }, reason: "unexpected owner 'legacy-owner' for mattermost_test"},
		"unknown function row":      {arrange: func(l *live) { l.functions["mystery"] = "GEN_3" }, reason: "unexpected Cloud Function inventory row 'mystery,GEN_3'"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.ignored = tc.ignored
			if tc.arrange != nil {
				tc.arrange(l)
			}
			l.run(t, "", "--full", "--yes").Refused(t, tc.reason)
			if !l.documents {
				t.Error("went on to delete the documents")
			}
		})
	}
}

func TestDecliningAnyWipeStopsTheTeardown(t *testing.T) {
	t.Parallel()
	for answers, reason := range map[string]string{
		"y n": "BYOK secrets remain", "y y n": "Cloud Functions remain", "y y y n": "Firebase Storage objects remain", "y y y y n": "Firestore data remains",
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.run(t, strings.ReplaceAll(answers, " ", "\n")+"\n", "--full").Refused(t, reason)
			if !l.documents {
				t.Error("deleted the documents")
			}
		})
	}
}

func TestDatabasesOwnedByTheCloudSQLAdministrator(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.databases["mattermost_test"] = "cloudsqlsuperuser"
	l.objects = false
	result := l.run(t, "", "--full", "--yes").Succeeded(t)
	result.Ordered(t, "logs job/octogee-sql-reset-mattermost", "sql databases delete mattermost_test", "logs job/octogee-sql-reset-mattermost")
	result.Never(t, "sql databases delete gitea_test")
	result.Never(t, "storage rm")
	if l.databases["mattermost_test"] != "mattermost" {
		t.Errorf("the new database belongs to %q", l.databases["mattermost_test"])
	}
}

// public gives the database instance a public address, which the script reaches through a local proxy.
func (l *live) public(t *testing.T) {
	proxy := t.TempDir()
	write(t, filepath.Join(proxy, "cloud-sql-proxy"), "#!/bin/sh\nexec /bin/sleep 60\n")
	if err := os.Chmod(filepath.Join(proxy, "cloud-sql-proxy"), 0o700); err != nil {
		t.Fatal(err)
	}
	l.path = proxy + ":" + os.Getenv("PATH")
	l.reports["addresses"] = "PRIMARY"
	l.passwords = map[string]string{l.target.CloudSQL.MattermostPasswordSecret: "mattermost secret", l.target.CloudSQL.GiteaPasswordSecret: "gitea secret"}
	l.tools["lsof"] = func(call) reply { return scripttest.Fail("") }
	l.tools["nc"] = func(call) reply { return reply{} }
	l.tools["psql"] = func(c call) reply {
		if l.ignored != "" && strings.HasPrefix(step(c), l.ignored) {
			return reply{}
		}
		user, sql := c.Flag("-U"), c.Args[len(c.Args)-1]
		switch {
		case c.Flag("-h") != "127.0.0.1" || c.Flag("-p") != "5433":
			return scripttest.Fail("connection refused")
		case c.Getenv("PGPASSWORD") != user+" secret":
			return scripttest.Fail("password authentication failed for user " + user)
		case l.reports["psql"] != "":
			return scripttest.Fail(l.reports["psql"])
		case strings.HasPrefix(sql, "DROP DATABASE IF EXISTS "+user+"_test;"):
			delete(l.databases, user+"_test")
		case strings.HasPrefix(sql, "CREATE DATABASE "+user+"_test;"):
			l.databases[user+"_test"], l.databases[user+"_test reset"] = user, "yes"
		case strings.Contains(sql, "count(*)"):
			if l.databases[c.Flag("-d")+" reset"] == "" {
				return scripttest.Out("7\n")
			}
			return scripttest.Out("0\n")
		}
		return reply{}
	}
}

func TestTeardownOfAPublicDatabaseInstance(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange func(*live)
		args    string
		reason  string
	}{
		"reset":   {},
		"resumed": {args: "--resume", arrange: func(l *live) { clear(l.workloads) }},
		"tables survive drop": {arrange: func(l *live) {
			l.ignored = "psql -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 5433 -U mattermost -d postgres -c CREATE"
		}, reason: "mattermost_test not empty"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLive(t)
			l.public(t)
			if tc.arrange != nil {
				tc.arrange(l)
			}
			result := l.run(t, "", append([]string{"--full", "--yes"}, strings.Fields(tc.args)...)...)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
				if !l.documents {
					t.Error("went on to delete the documents")
				}
				return
			}
			result.Succeeded(t)
			result.Ordered(t, "psql -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 5433 -U mattermost -d postgres -c DROP", "secrets delete gitea-api-token-test", "-U gitea -d postgres -c DROP", "firestore:delete")
			for _, database := range []string{"mattermost_test", "gitea_test"} {
				if l.databases[database+" reset"] == "" {
					t.Errorf("kept the data of %s", database)
				}
				result.Never(t, "sql databases", database)
			}
			if tc.args == "" && l.databases["platform reset"] == "" {
				t.Error("kept the platform database")
			}
			if len(l.manifests) > 0 && strings.Contains(l.manifests[0], "--private-ip") {
				t.Error("the agent store job asks for a private route")
			}
		})
	}
}

// job returns the commands that a reset job runs in its named container.
func job(t *testing.T, manifests []string, container string) string {
	t.Helper()
	for _, manifest := range manifests {
		var found struct {
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name string
							Args []string
						}
					}
				}
			}
		}
		if err := yaml.Unmarshal([]byte(manifest), &found); err != nil {
			t.Fatal(err)
		}
		for _, c := range found.Spec.Template.Spec.Containers {
			if c.Name == container {
				return c.Args[0]
			}
		}
	}
	t.Fatalf("no job runs %s", container)
	return ""
}

var psqlVariable = regexp.MustCompile(`:(['"])database['"]`)

func TestResetJobs(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	l.run(t, "", "--full", "--yes").Succeeded(t)
	store := l.target.CloudSQL.AgentStoreDatabase
	owner, agents := job(t, l.manifests, "reset-owner"), job(t, l.manifests, "reset-agent-store")
	run := func(t *testing.T, commands string, environment map[string]string, psql func(call) reply) scripttest.Result {
		path := filepath.Join(t.TempDir(), "job")
		write(t, path, "#!/bin/sh\nset -eu\n"+commands)
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
		return scripttest.Script{Path: path, Env: environment, Tools: tools{"psql": psql, "pg_isready": func(call) reply { return reply{} }}}.Run(t)
	}
	for name, tc := range map[string]struct{ before, after, reports, reason string }{
		"application's database": {before: "mattermost", after: "mattermost, empty", reports: "mattermost"},
		"missing database":       {after: "mattermost, empty", reports: "mattermost"},
		"administrator's":        {before: "cloudsqlsuperuser", after: "cloudsqlsuperuser", reports: "cloudsqlsuperuser"},
		"another application's":  {before: "legacy", after: "legacy", reason: "Unexpected owner for mattermost_test: legacy"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			state := tc.before
			result := run(t, owner, map[string]string{"PGUSER": "mattermost"}, func(c call) reply {
				sql := c.Flag("-c")
				if sql == "" {
					// psql expands variables in its input but not in -c.
					for _, arg := range c.Args {
						if value, found := strings.CutPrefix(arg, "database="); found {
							sql = psqlVariable.ReplaceAllString(c.Stdin, "${1}"+value+"${1}")
						}
					}
				}
				switch sql = strings.TrimSpace(sql); {
				case strings.HasPrefix(sql, "SELECT pg_get_userbyid(datdba)") && strings.Contains(sql, "'mattermost_test'"):
					return scripttest.Out(state + "\n")
				case strings.HasPrefix(sql, "SELECT pg_terminate_backend") && strings.Contains(sql, "'mattermost_test'"):
				case sql == `DROP DATABASE "mattermost_test";` && state != "":
					state = ""
				case sql == `CREATE DATABASE "mattermost_test";` && state == "":
					state = "mattermost, empty"
				case strings.HasPrefix(sql, "SELECT count(*)") && state == "mattermost, empty":
					return scripttest.Out("0\n")
				default:
					return scripttest.Fail("syntax error at or near " + sql)
				}
				return reply{}
			})
			if tc.reason != "" {
				result.Refused(t, tc.reason)
			} else if result.Succeeded(t); !strings.Contains(result.Stdout, "OCTOGEE_DATABASE_OWNER="+tc.reports+"\n") {
				t.Errorf("reported %q", result.Stdout)
			}
			if state != tc.after {
				t.Errorf("left %q, want %q", state, tc.after)
			}
		})
	}
	for name, tc := range map[string]struct{ dsn, reason string }{
		"administrator":    {dsn: "postgresql://admin:p%40ss@10.89.0.4:5432/" + store + "?sslmode=verify-ca"},
		"another database": {dsn: "postgresql://admin:secret@10.89.0.4:5432/agents_prod", reason: "selects agents_prod, not " + store},
		"no administrator": {dsn: "postgresql://10.89.0.4:5432/" + store, reason: "names no administrator"},
		"no database":      {dsn: "postgresql://admin:secret@10.89.0.4:5432", reason: "selects no database"},
		"not an address":   {dsn: "admin", reason: "is not a URL"},
	} {
		t.Run("agent store/"+name, func(t *testing.T) {
			t.Parallel()
			result := run(t, agents, map[string]string{"AGENT_STORE_ADMIN_DSN": tc.dsn, "AGENT_STORE_DATABASE": store}, func(call) reply { return reply{} })
			if tc.reason != "" {
				result.Refused(t, tc.reason).Never(t, "psql")
				return
			}
			result.Succeeded(t)
			for _, c := range result.Matching("psql") {
				if c.Flag("-d") != "postgresql://admin:p%40ss@127.0.0.1:5432/"+store || c.Flag("-f") != "/reset/agent-store-reset.sql" {
					t.Errorf("ran %s", c)
				}
			}
		})
	}
}
