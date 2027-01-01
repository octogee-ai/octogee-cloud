package operator

import (
	"cmp"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

// environment is an installed environment as verify-env.sh reads it. A key of objects is kind/name.
type environment struct {
	id         string
	target     deploymentTarget
	objects    map[string]object
	unreadable map[string]bool
	instance   *sqlInstance
	secrets    map[string]string
	pages      map[string]string
	account    object
	token      object
	broker     map[string]string
	issues     int
	head       string
	floor      string
	services   int
	extension  string
}

const release = "abcdef1-oc2026.7.1"

func image(name, tag string) string {
	return "registry.example/" + name + ":" + tag + "@sha256:" + strings.Repeat("a", 64)
}

func labelled(name string, labels object) object {
	return object{"metadata": object{"name": name, "labels": labels}}
}

func workload(name string, labels object, containers ...any) object {
	o := labelled(name, labels)
	o["spec"] = object{"replicas": 1, "template": object{"metadata": object{"labels": labels}, "spec": object{"containers": containers}}}
	o["status"] = object{"readyReplicas": 1}
	return o
}

// set replaces the value at a path of map keys and list positions.
func set(value any, to any, path ...string) {
	for i, key := range path {
		last := i == len(path)-1
		switch at := value.(type) {
		case object:
			if last {
				at[key] = to
			}
			value = at[key]
		case []any:
			n, _ := strconv.Atoi(key)
			if last {
				at[n] = to
			}
			value = at[n]
		}
	}
}

func newEnvironment(t *testing.T, id string) *environment {
	t.Helper()
	e := &environment{id: id, target: target(t, id), objects: map[string]object{}, unreadable: map[string]bool{}, instance: newSQLInstance(t, id), head: "abcdef1234567890", floor: "2", services: 12, issues: http.StatusOK,
		account: object{"id": "u1", "username": "root", "roles": "system_user system_admin"},
		token:   object{"id": "t1", "user_id": "u1", "description": "octogee platform admin PAT", "is_active": true},
		broker:  map[string]string{"octogee-gateway-shared-2": "ok"}}
	set(e.instance.settings, e.target.CloudSQL.PointInTimeRecoveryEnabled, "settings", "backupConfiguration", "pointInTimeRecoveryEnabled")
	add := func(kind string, o object) { e.objects[kind+"/"+o["metadata"].(object)["name"].(string)] = o }

	add("deployment", workload("cloud-sql-proxy", object{}, object{"name": "proxy", "image": "proxy:1"}))
	add("deployment", workload("mattermost", object{}, object{"name": "mattermost", "image": "mattermost:1",
		"env": []any{object{"name": "MM_SQLSETTINGS_DATASOURCE", "value": "postgres://mattermost@cloud-sql-proxy:5432/mattermost_test"}}}))
	add("deployment", workload("octogee-gitea", object{}, object{"name": "gitea", "image": "gitea:1"}))
	for _, name := range []string{"octogee-api", "glm-controller"} {
		add("deployment", workload(name, object{}, object{"name": name}))
		add("pod", pod(name+"-1", object{"app": name}, nil))
		add("pod", pod(name+"-2", object{"app": name}, nil))
		stopping := pod(name+"-0", object{"app": name}, nil)
		set(stopping, "2026-01-01T00:00:00Z", "metadata", "deletionTimestamp")
		add("pod", stopping)
	}
	for name, o := range fleet() {
		e.objects[name] = o
	}
	owner := object{"app.kubernetes.io/managed-by": "glm-controller", "octogee.ai/controller": "cowboy", "octogee.ai/deployment-target": id, "octogee.ai/gateway-id": "builder-a",
		"octogee.ai/release": "octogee-gw-builder-a", "octogee.ai/lifecycle-identity": "gateway-builder-a"}
	add("serviceaccount", labelled("octogee-gw-builder-a", owner))
	add("serviceaccount", labelled("octogee-api", object{}))

	host := func(origin string) object { return object{"host": strings.TrimPrefix(origin, "https://")} }
	git, chat := origin(t, id, "git"), origin(t, id, "mattermost")
	edge := labelled("octogee-edge-ingress", nil)
	edge["spec"] = object{"rules": []any{object{"host": "api.example"}, host(git), host(chat)}}
	edge["status"] = object{"loadBalancer": object{"ingress": []any{object{"ip": "192.0.2.1"}}}}
	add("ingress", edge)
	certificate := labelled("api-test", nil)
	certificate["spec"], certificate["status"] = object{"domains": []any{"api.example"}}, object{"certificateStatus": "Active"}
	add("managedcertificate", certificate)
	login := "302 https://accounts.google.com/o/oauth2/v2/auth"
	e.pages = map[string]string{"https://api.example/health": "200 ", git + "/": login, chat + "/api/v4/system/ping": login, "https://api.example/api/auth/mattermost": "401", e.target.SiteOrigin: "200"}

	public, private := signingKeys(t)
	e.secrets = map[string]string{e.target.CloudSQL.MattermostPasswordSecret: "database password", "FLEET_CONTROLLER_PRIVATE_KEY": private, "FLEET_CONTROLLER_PUBLIC_KEY": public}
	secret := func(name string, data map[string]string) {
		o, encoded := labelled(name, nil), object{}
		for key, value := range data {
			encoded[key] = base64.StdEncoding.EncodeToString([]byte(value))
		}
		o["data"] = encoded
		add("secret", o)
	}
	secret("mattermost-gateway", map[string]string{"admin_user": "root", "admin_pass": "password", "admin_token": "token", "admin_token_id": "t1",
		"admin_token_fingerprint": fmt.Sprintf("%x", sha256.Sum256([]byte("token"))), "admin_user_id": "u1", "team_id": "team"})
	secret("mattermost-cloud-sql", map[string]string{"password": "database password"})
	secret("gitea-token", map[string]string{"token": "gitea token"})
	secret("octogee-fleet-controller", map[string]string{"private-key": private, "public-key": public})
	return e
}

func origin(t *testing.T, id, surface string) string {
	t.Helper()
	raw, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Targets map[string]map[string]any
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	return document.Targets[id][surface+"Origin"].(string)
}

func signingKeys(t *testing.T) (public, private string) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))
}

func pod(name string, labels, spec object) object {
	o := labelled(name, labels)
	o["spec"] = spec
	o["status"] = object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}}, "containerStatuses": []any{object{"name": "gateway", "restartCount": 0}}}
	return o
}

const computeClass = "octogee-gateway-owner"

// fleet is two shared gateways on their own nodes and one gateway bound to its owner.
func fleet() map[string]object {
	objects := map[string]object{}
	priority := func(spot bool) object {
		return object{"podFamily": "general-purpose", "spot": spot, "location": object{"locationPolicy": "ANY", "zones": []any{"zone-a", "zone-b"}}}
	}
	objects["computeclass/"+computeClass] = object{"metadata": object{"name": computeClass}, "spec": object{"priorities": []any{priority(true), priority(false)},
		"autopilot": object{"enabled": true}, "activeMigration": object{"optimizeRulePriority": true}, "nodePoolAutoCreation": object{"enabled": true}, "whenUnsatisfiable": "DoNotScaleUp"}}
	for i, instance := range []string{"shared-2", "shared-10", "builder-a"} {
		class, node := "shared", object{"topology.kubernetes.io/zone": fmt.Sprintf("zone-%d", i)}
		selector := object{}
		if instance == "builder-a" {
			class, selector["cloud.google.com/compute-class"] = "builder", computeClass
			node["cloud.google.com/compute-class"], node["cloud.google.com/gke-spot"] = computeClass, "true"
		}
		name, labels := "octogee-gateway-"+instance, object{"app": "octogee-gateway", "app.kubernetes.io/name": "octogee-gateway", "gateway-class": class, "gateway-instance": instance, "gateway-id": instance}
		containers := []any{object{"name": "gateway", "image": image("octogee-gateway", release)},
			object{"name": "gateway-edge", "image": image("gateway-edge", release), "env": []any{object{"name": "MM_INTERNAL_URL", "value": "http://mattermost:8065"}}}}
		deployment := workload(name, labels, containers...)
		set(deployment, selector, "spec", "template", "spec", "nodeSelector")
		set(deployment, []any{object{"name": "data", "emptyDir": object{}}}, "spec", "template", "spec", "volumes")
		objects["deployment/"+name] = deployment
		objects["pod/"+name+"-1"] = pod(name+"-1", labels, object{"nodeName": "node-" + instance, "nodeSelector": selector, "containers": containers})
		objects["node/node-"+instance] = labelled("node-"+instance, node)
		budget := labelled(name, nil)
		budget["spec"] = object{"minAvailable": 1, "unhealthyPodEvictionPolicy": "AlwaysAllow", "selector": object{"matchLabels": object{"app": "octogee-gateway", "gateway-instance": instance}}}
		objects["poddisruptionbudget/"+name] = budget
	}
	stopping := workload("octogee-gateway-shared-1", object{"app": "octogee-gateway", "app.kubernetes.io/name": "octogee-gateway", "gateway-class": "shared", "gateway-instance": "shared-1"})
	set(stopping, "2026-01-01T00:00:00Z", "metadata", "deletionTimestamp")
	objects["deployment/octogee-gateway-shared-1"] = stopping
	return objects
}

var (
	pathStep = regexp.MustCompile(`\.([\w-]+)|\[(\d+|\*)\]|\[\?\(@\.name=="([^"]+)"\)\]`)
	ranged   = regexp.MustCompile(`^\{range ([^}]+)\}\{([^}]+)\}\{"([^"]+)"\}\{end\}$`)
)

func find(values []any, path string) []any {
	for _, part := range pathStep.FindAllStringSubmatch(path, -1) {
		var next []any
		for _, value := range values {
			switch at := value.(type) {
			case object:
				if found, ok := at[part[1]]; ok && part[1] != "" {
					next = append(next, found)
				}
			case []any:
				for i, element := range at {
					if named, _ := element.(object); part[2] == "*" || part[2] == strconv.Itoa(i) || part[3] != "" && named["name"] == part[3] {
						next = append(next, element)
					}
				}
			}
		}
		values = next
	}
	return values
}

// jsonpath prints what kubectl prints for the forms of jsonpath that the scripts use.
func jsonpath(o object, expression string) string {
	show := func(values []any, end string) string {
		var out strings.Builder
		for _, value := range values {
			if _, text := value.(string); !text {
				raw, _ := json.Marshal(value)
				value = string(raw)
			}
			fmt.Fprintf(&out, "%s%s", value, end)
		}
		return out.String()
	}
	if match := ranged.FindStringSubmatch(expression); match != nil {
		var values []any
		for _, element := range find([]any{o}, match[1]) {
			values = append(values, find([]any{element}, match[2])...)
		}
		return show(values, strings.ReplaceAll(match[3], `\n`, "\n"))
	}
	return show(find([]any{o}, strings.Trim(expression, "{}")), "")
}

var plural = regexp.MustCompile(`(?:(s)es|s)$`)

func (e *environment) get(t *testing.T, c call) reply {
	words := c.Operands("--context", "-n", "-l", "-o")
	kind := map[string]string{"deploy": "deployment", "ingress": "ingress", "pvc": "persistentvolumeclaim"}[words[1]]
	kind = cmp.Or(kind, plural.ReplaceAllString(words[1], "$1"))
	if kind != "node" && kind != "computeclass" && c.Flag("-n") != e.target.Namespace {
		t.Errorf("reached namespace %q: %s", c.Flag("-n"), c)
	}
	if e.unreadable[kind] {
		return scripttest.Fail("Forbidden")
	}
	output := c.Flag("-o")
	if len(words) > 2 {
		o, found := e.objects[kind+"/"+words[2]]
		switch key, template := strings.CutPrefix(output, `go-template={{index .data "`); {
		case !found:
			return scripttest.Fail("NotFound")
		case template:
			value, _ := o["data"].(object)[strings.TrimSuffix(key, `"}}`)].(string)
			return scripttest.Out(value)
		}
		return scripttest.Out(jsonpath(o, strings.TrimPrefix(output, "jsonpath=")))
	}
	items, listed := []any{}, ""
	for _, key := range slices.Sorted(maps.Keys(e.objects)) {
		if of, name, _ := strings.Cut(key, "/"); of == kind && selects(c.Flag("-l"), e.objects[key]) {
			items, listed = append(items, e.objects[key]), listed+cmp.Or(map[string]string{"deployment": "deployment.apps"}[kind], kind)+"/"+name+"\n"
		}
	}
	if output == "name" {
		return scripttest.Out(listed)
	}
	raw, err := json.Marshal(object{"items": items})
	if err != nil {
		t.Error(err)
	}
	return scripttest.Out(string(raw))
}

func selects(selector string, o object) bool {
	labels, _ := o["metadata"].(object)["labels"].(object)
	for _, term := range strings.Split(selector, ",") {
		key, value, valued := strings.Cut(term, "=")
		if actual, found := labels[key]; term != "" && (!found || valued && actual != value) {
			return false
		}
	}
	return true
}

func (e *environment) kubectl(t *testing.T, gitea string) func(call) reply {
	selected := "another-cluster"
	return func(c call) reply {
		line := strings.Join(c.Operands("--context", "-n"), " ")
		switch {
		case strings.HasPrefix(line, "config use-context "):
			selected = c.Args[2]
			return reply{}
		case line == "config current-context":
			return scripttest.Out(selected + "\n")
		case c.Flag("--context") != e.target.context():
			t.Errorf("reached cluster %q: %s", c.Flag("--context"), c)
		case strings.HasPrefix(line, "get "):
			return e.get(t, c)
		case strings.HasPrefix(line, "port-forward "):
			return scripttest.Out("Forwarding from 127.0.0.1:40123 -> 8065\n")
		case strings.HasPrefix(line, "logs "):
			return scripttest.Out("listening\n")
		case strings.HasPrefix(line, "exec deployment/"):
			name := strings.TrimPrefix(c.Operands("--context", "-n")[1], "deployment/")
			if e.broker[name] == "ok" {
				return reply{}
			}
			return scripttest.Fail(cmp.Or(e.broker[name], name+" has no assigned tenant for the Gitea broker probe"))
		case strings.HasPrefix(line, "exec "):
			return platformConsumer(t, c, e.target.Namespace, "gitea token", gitea)
		}
		t.Errorf("unexpected kubectl call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

// platformConsumer runs the probe that a script sends into a pod, with the variables of that pod. It names no Gitea
// address for octogee-api, as in the chart, so the probe has to find the service of its own namespace. The image of
// glm-controller holds its own binary and nothing else.
func platformConsumer(t *testing.T, c call, namespace, token, gitea string) reply {
	command := c.Args[slices.Index(c.Args, "--")+1:]
	if c.Flag("-c") == "glm-controller" {
		if !slices.Equal(command, []string{"/usr/local/bin/octogee-fleet-controller", "verify-gitea"}) {
			return scripttest.Fail(fmt.Sprintf("exec: %q: executable file not found in $PATH", command[0]))
		}
		for _, path := range []string{"/api/v1/user", "/api/v1/repos/issues/search?limit=1"} {
			request, err := http.NewRequest(http.MethodGet, gitea+path, nil)
			if err != nil {
				t.Error(err)
				return scripttest.Fail("")
			}
			request.Header.Set("Authorization", "token "+token)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				return scripttest.Fail(err.Error())
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				return scripttest.Fail(response.Status)
			}
		}
		return reply{}
	}
	at := slices.Index(command, "node")
	probe := exec.Command("node", command[at+1:]...)
	service := "http://octogee-gitea-http." + namespace + ".svc.cluster.local:3000"
	probe.Args[len(probe.Args)-1] = fmt.Sprintf("const real = fetch; globalThis.fetch = (url, init) => real(String(url).replace(%q, %q), init);", service, gitea) + command[len(command)-1]
	probe.Env = []string{"PATH=" + c.Getenv("PATH"), "GITEA_TOKEN=" + token, "GITEA_URL=", "K8S_NAMESPACE=" + namespace}
	if at > 0 {
		probe.Env = append(probe.Env, command[1:at]...)
	}
	if out, err := probe.CombinedOutput(); err != nil {
		return scripttest.Fail(string(out))
	}
	return reply{}
}

func (e *environment) curl(t *testing.T) func(call) reply {
	return func(c call) reply {
		url := c.Args[slices.IndexFunc(c.Args, func(arg string) bool { return strings.HasPrefix(arg, "http") })]
		if path, local := strings.CutPrefix(url, "http://127.0.0.1:40123/api/v4/users/"); local {
			answer := map[string]object{"me": e.account, "tokens/t1": e.token}[path]
			if c.Flag("-H") != "Authorization: Bearer token" || answer == nil {
				return scripttest.Out(`{"status_code":401}`)
			}
			raw, err := json.Marshal(answer)
			if err != nil {
				t.Error(err)
			}
			return scripttest.Out(string(raw))
		}
		page, found := e.pages[url]
		if !found {
			t.Errorf("unexpected page %s", url)
		}
		if page == "" {
			return scripttest.Fail("could not connect")
		}
		return scripttest.Out(page)
	}
}

func (e *environment) verify(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "token gitea token":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v1/user":
			_, _ = w.Write([]byte(`{"login":"octogee-admin"}`))
		case r.URL.Path == "/api/v1/repos/issues/search":
			w.WriteHeader(e.issues)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	raw, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	root := checkout(t, map[string]string{"targets.json": string(raw), "charts/octogee/values.test.yaml": "gatewayFleet: {}\n", "scripts/product/env.sh": e.extension,
		"variables.tf": "variable \"project_id\" {\n  default = \"control-plane\"\n}\nvariable \"monitoring_iap_domain\" {\n  default = \"monitoring.example\"\n}\n"})
	return scripttest.Script{Path: root + "/scripts/verify-env.sh", Args: append([]string{"--env=test", "--deployment-target=" + e.id}, args...),
		Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": root + "/targets.json", "OCTOGEE_CONTROL_PLANE_VARIABLES": filepath.Join(root, "variables.tf"), "SHARED_POOL_MIN_REPLICAS": e.floor},
		Tools: tools{"go": targettest.Go(t), "kubectl": e.kubectl(t, server.URL), "curl": e.curl(t),
			"sleep": func(call) reply { return reply{} },
			"git":   func(call) reply { return scripttest.Out(e.head + "\n") },
			"helm": func(c call) reply {
				if c.Flag("--kube-context") != e.target.context() {
					t.Errorf("reached another cluster: %s", c)
				}
				return scripttest.Out(`[{"name":"octogee-gitea","chart":"gitea-1"}]`)
			},
			"gcloud": func(c call) reply {
				switch line := strings.Join(c.Operands("--region", "--project"), " "); {
				case strings.HasPrefix(line, "container clusters get-credentials "):
					return reply{}
				case strings.HasPrefix(line, "sql "):
					return e.instance.gcloud(t)(c)
				case line == "run services list":
					return scripttest.Out(strings.Repeat("service\n", e.services))
				case line == "secrets versions access latest" && e.secrets[c.Flag("--secret")] != "":
					return scripttest.Out(e.secrets[c.Flag("--secret")])
				}
				return scripttest.Fail("NOT_FOUND")
			}}}.Run(t)
}

// Each fault belongs to a run that has other faults which do not hide it. A run's faults must all reach the summary.
func TestVerifyEnvironmentReportsEveryFault(t *testing.T) {
	t.Parallel()
	gateway := []string{"spec", "template", "spec", "containers"}
	type fault struct {
		run     string
		arrange func(*testing.T, *environment)
		reason  string
	}
	report := func(faults map[string]fault, heading, verdict string, accepted bool) {
		runs := map[string][]string{}
		for _, name := range slices.Sorted(maps.Keys(faults)) {
			runs[faults[name].run] = append(runs[faults[name].run], name)
		}
		for run, names := range runs {
			t.Run(run, func(t *testing.T) {
				t.Parallel()
				e := newEnvironment(t, "test-west")
				for _, name := range names {
					faults[name].arrange(t, e)
				}
				result := e.verify(t)
				if accepted != (result.Exit == 0) || !strings.Contains(result.Stdout, verdict) {
					t.Errorf("exit %d without %q", result.Exit, verdict)
				}
				_, summary, _ := strings.Cut(result.Stdout, heading)
				for _, name := range names {
					if !strings.Contains(summary, faults[name].reason) {
						t.Errorf("%s: did not report %q", name, faults[name].reason)
					}
				}
				if t.Failed() {
					t.Log(result.Output())
				}
			})
		}
	}
	report(map[string]fault{
		"database proxy down": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["deployment/cloud-sql-proxy"], 0, "status", "readyReplicas")
		}, "cloud-sql-proxy not ready"},
		"no database recovery": {"broken", func(t *testing.T, e *environment) {
			set(e.instance.settings, false, "settings", "deletionProtectionEnabled")
		}, "backup policy drifted"},
		"recovery unreadable": {"unreadable", func(t *testing.T, e *environment) { e.instance.fail = "sql instances describe" }, "Cannot read Cloud SQL backup policy"},
		"chat down": {"stopped", func(t *testing.T, e *environment) {
			set(e.objects["deployment/mattermost"], 0, "status", "readyReplicas")
		}, "Mattermost not ready"},
		"old database password": {"broken", func(t *testing.T, e *environment) { e.secrets[e.target.CloudSQL.MattermostPasswordSecret] = "new" }, "password does not match Secret Manager"},
		"revoked token":         {"broken", func(t *testing.T, e *environment) { e.token["is_active"] = false }, "not the tracked active platform PAT"},
		"demoted administrator": {"unreadable", func(t *testing.T, e *environment) { e.account["roles"] = "system_user" }, "not the tracked active platform PAT"},
		"untracked token": {"replaced", func(t *testing.T, e *environment) {
			set(e.objects["secret/mattermost-gateway"], "b2xk", "data", "admin_token")
		}, "does not match its tracked PAT fingerprint"},
		"git down": {"stopped", func(t *testing.T, e *environment) {
			set(e.objects["deployment/octogee-gitea"], 0, "status", "readyReplicas")
		}, "Gitea not ready"},
		"git broker broken": {"broken", func(t *testing.T, e *environment) { e.broker["octogee-gateway-shared-2"] = "HTTP 403" }, "Gitea admin broker contract failed"},
		"no tenant anywhere": {"unreadable", func(t *testing.T, e *environment) {
			e.broker = map[string]string{"octogee-gateway-shared-10": "ok"}
			set(e.objects["deployment/octogee-gateway-shared-10"], 0, "status", "readyReplicas")
		}, "Gitea admin broker contract failed"},
		"token without issues": {"broken", func(t *testing.T, e *environment) { e.issues = http.StatusForbidden }, "Gitea token consumer validation failed"},
		"second consumer broken": {"replaced", func(t *testing.T, e *environment) {
			set(e.objects["pod/glm-controller-2"], []any{}, "status", "conditions")
			set(e.objects["pod/glm-controller-1"], "Failed", "status", "phase")
		}, "no Ready non-terminating glm-controller pod"},
		"pool below its floor": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["deployment/octogee-gateway-shared-10"], 0, "status", "readyReplicas")
		}, "1 Ready slot(s), below minReplicas=2"},
		"shared gateway on spot": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["node/node-shared-2"], "true", "metadata", "labels", "cloud.google.com/gke-spot")
		}, "must run on on-demand capacity"},
		"unowned account": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["serviceaccount/octogee-gw-builder-a"], "test-other", "metadata", "labels", "octogee.ai/deployment-target")
		}, "octogee-gw-builder-a: missing or invalid octogee.ai/deployment-target"},
		"accounts unreadable": {"unreadable", func(t *testing.T, e *environment) { e.unreadable["serviceaccount"] = true }, "could not verify dynamic gateway KSA ownership"},
		"gateway on a disk": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["deployment/octogee-gateway-shared-2"], []any{object{"name": "data", "persistentVolumeClaim": object{}}}, "spec", "template", "spec", "volumes")
		}, "Storage mode mismatch"},
		"leftover disks": {"broken", func(t *testing.T, e *environment) {
			for _, name := range []string{"one", "two"} {
				e.objects["persistentvolumeclaim/"+name] = labelled(name, object{"app.kubernetes.io/name": "octogee-gateway"})
			}
		}, "Orphan gateway PVC: persistentvolumeclaim/two"},
		"no address":           {"broken", func(t *testing.T, e *environment) { delete(e.objects["ingress/octogee-edge-ingress"], "status") }, "has NO ADDRESS"},
		"ingresses unreadable": {"unreadable", func(t *testing.T, e *environment) { e.unreadable["ingress"] = true }, "Could not read the ingresses"},
		"certificate failed": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["managedcertificate/api-test"], "FailedNotVisible", "status", "certificateStatus")
		}, "api-test (api.example): FailedNotVisible"},
		"certificates unreadable": {"unreadable", func(t *testing.T, e *environment) { e.unreadable["managedcertificate"] = true }, "Could not read the managed certificates"},
		"old signing key": {"broken", func(t *testing.T, e *environment) {
			public, private := signingKeys(t)
			e.secrets["FLEET_CONTROLLER_PRIVATE_KEY"], e.secrets["FLEET_CONTROLLER_PUBLIC_KEY"] = private, public
		}, "keypair drift"},
		"unrelated public key": {"unreadable", func(t *testing.T, e *environment) { e.secrets["FLEET_CONTROLLER_PUBLIC_KEY"], _ = signingKeys(t) }, "does not derive from FLEET_CONTROLLER_PRIVATE_KEY"},
		"no login route":       {"broken", func(t *testing.T, e *environment) { e.pages["https://api.example/api/auth/mattermost"] = "404" }, "rule missing or octogee-api not deployed"},
		"site down":            {"broken", func(t *testing.T, e *environment) { e.pages[e.target.SiteOrigin] = "500" }, "HTTP 500 (expected 200)"},
		"old gateway pod": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["pod/octogee-gateway-shared-10-1"], []any{object{"name": "gateway"}, object{"name": "chat-proxy"}}, "spec", "containers")
		}, "octogee-gateway-shared-10-1: no gateway-edge container"},
		"pods unreadable": {"unreadable", func(t *testing.T, e *environment) { e.unreadable["pod"] = true }, "Could not read the gateway pods"},
		"api down": {"broken", func(t *testing.T, e *environment) {
			set(e.objects["deployment/octogee-api"], 0, "status", "readyReplicas")
		}, "octogee-api not ready"},
		"edge without chat": {"unreadable", func(t *testing.T, e *environment) {
			set(e.objects["deployment/octogee-gateway-shared-2"], []any{}, append(gateway, "1", "env")...)
		}, "gateway-edge missing MM_INTERNAL_URL"},
		"product check failed": {"broken", func(t *testing.T, e *environment) {
			e.extension = "ENV_VERIFY_SECTIONS+=(product_check)\nproduct_check() { fail 'product check failed'; }\n"
		}, "product check failed"},
	}, "Failures (", "Run with --fix", false)
	report(map[string]fault{
		"git without login": {"suspicious", func(t *testing.T, e *environment) { e.pages[origin(t, "test-west", "git")+"/"] = "200 " }, "admin access may be ungated"},
		"chat login elsewhere": {"suspicious", func(t *testing.T, e *environment) {
			e.pages[origin(t, "test-west", "mattermost")+"/api/v4/system/ping"] = "302 https://login.example"
		}, "expected Google IAP login redirect"},
		"older gateway build": {"suspicious", func(t *testing.T, e *environment) { e.head = "1234567890abcdef" }, "Build: abcdef1 (HEAD is 1234567"},
		"mixed gateway bundle": {"suspicious", func(t *testing.T, e *environment) {
			set(e.objects["pod/octogee-gateway-shared-10-1"], []any{object{"name": "gateway", "image": image("octogee-gateway", release)}, object{"name": "gateway-edge", "image": image("gateway-edge", "0000000-oc1")}}, "spec", "containers")
		}, "octogee-gateway-shared-10-1: bundle identity mismatch"},
		"crash loop": {"suspicious", func(t *testing.T, e *environment) {
			set(e.objects["pod/octogee-gateway-shared-2-1"], 9, "status", "containerStatuses", "0", "restartCount")
		}, "restarted 9 times"},
		"no public address":      {"no addresses", func(t *testing.T, e *environment) { delete(e.objects, "ingress/octogee-edge-ingress") }, "No ingresses found"},
		"no certificate":         {"no addresses", func(t *testing.T, e *environment) { delete(e.objects, "managedcertificate/api-test") }, "No managed certificates found"},
		"floor unknown":          {"suspicious", func(t *testing.T, e *environment) { e.floor = "" }, "SHARED_POOL_MIN_REPLICAS is not set"},
		"functions not deployed": {"suspicious", func(t *testing.T, e *environment) { e.services = 3 }, "Only 3 Cloud Run services found"},
	}, "Warnings (", "do not promote blindly", true)
}

func TestVerifyEnvironmentPrintsRepairsForItsTarget(t *testing.T) {
	t.Parallel()
	e := newEnvironment(t, "test-west")
	set(e.objects["deployment/cloud-sql-proxy"], 0, "status", "readyReplicas")
	e.secrets[e.target.CloudSQL.MattermostPasswordSecret] = "new"
	result := e.verify(t, "--fix").Refused(t, "./scripts/setup-mattermost.sh --env=test --deployment-target=test-west")
	upgradesOnlyWithTargetValues(t, result.Stdout, "test-west", e.target.context(), 1)
}

func TestVerifyEnvironmentAcceptsAHealthyOne(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"test-west", "test-central"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			result := newEnvironment(t, id).verify(t).Succeeded(t)
			if !strings.Contains(result.Stdout, "ALL GREEN") || !strings.Contains(result.Stdout, "Gateway deployment: octogee-gateway-shared-2 ") {
				t.Errorf("not healthy:\n%s", result.Output())
			}
			for _, name := range []string{"octogee-api-1", "octogee-api-2", "glm-controller-1", "glm-controller-2"} {
				if len(result.Matching("exec", " "+name+" ")) != 1 {
					t.Errorf("did not authenticate from %s", name)
				}
			}
		})
	}
}
