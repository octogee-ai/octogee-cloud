package operator

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type (
	call  = scripttest.Call
	reply = scripttest.Reply
	tools = map[string]func(call) reply
)

type deploymentTarget struct {
	Environment, FirebaseProjectID, HostingProjectID, ClusterProjectID, Region, ClusterName, Namespace, SiteOrigin, AppOrigin string
	CloudSQL                                                                                                                  struct {
		ProjectID, Instance, Region, MattermostPasswordSecret, GiteaPasswordSecret, ConnectionNameSecret, PlatformStateInstance, AgentStoreDatabase string
		PointInTimeRecoveryEnabled                                                                                                                  bool
	}
}

func (d deploymentTarget) context() string {
	return "gke_" + d.ClusterProjectID + "_" + d.Region + "_" + d.ClusterName
}

// registry is the shared fixture plus test-west, whose data project is not its cluster project.
var registry = sync.OnceValues(func() ([]byte, error) {
	raw, err := os.ReadFile(scripttest.Path("core/src/fixtures/deployment-targets.json"))
	if err != nil {
		return nil, err
	}
	var document, copied struct {
		SchemaVersion int                       `json:"schemaVersion"`
		ActiveTargets map[string]string         `json:"activeTargets"`
		Targets       map[string]map[string]any `json:"targets"`
	}
	if err := errors.Join(json.Unmarshal(raw, &document), json.Unmarshal(raw, &copied)); err != nil {
		return nil, err
	}
	west := copied.Targets["test-central"]
	west["region"] = "us-west1"
	west["firebaseProjectId"] = "west-data"
	west["customerHostingProjectId"] = "west-hosting"
	west["cloudSql"].(map[string]any)["pointInTimeRecoveryEnabled"] = true
	west["ingress"] = map[string]string{"edgeStaticIpName": "west-edge", "mattermostStaticIpName": "west-mattermost", "giteaStaticIpName": "west-gitea", "previewStaticIpName": "west-preview"}
	document.Targets["test-west"] = west
	return json.Marshal(document)
})

func target(t testing.TB, id string) deploymentTarget {
	t.Helper()
	raw, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	var document struct{ Targets map[string]deploymentTarget }
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	found, ok := document.Targets[id]
	if !ok {
		t.Fatalf("no deployment target %s", id)
	}
	return found
}

var buildTargetCommand = sync.OnceValues(func() ([]byte, error) {
	directory, err := os.MkdirTemp("", "deployment-target")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	binary := filepath.Join(directory, "deployment-target")
	command := exec.Command("go", "-C", scripttest.Path("core/go"), "build", "-buildvcs=false", "-o", binary, "./cmd/deployment-target")
	if out, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%w\n%s", err, out)
	}
	return os.ReadFile(binary)
})

// goBuild answers the scripts' own build of the target command with one binary built for the whole package.
func goBuild(t testing.TB) func(call) reply {
	return func(c call) reply {
		if !c.Has("build", "./cmd/deployment-target") {
			return scripttest.Fail("unexpected go " + c.String())
		}
		binary, err := buildTargetCommand()
		if err == nil {
			err = os.WriteFile(c.Flag("-o"), binary, 0o700)
		}
		if err != nil {
			t.Error(err)
			return scripttest.Fail(err.Error())
		}
		return reply{}
	}
}

// checkout links the repository into a new directory. The root, scripts and every parent of a given file
// are real directories, so that a script may write there and a file may replace the one in the repository.
func checkout(t testing.TB, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	real := map[string]bool{".": true, "scripts": true}
	for name := range files {
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			real[parent] = true
		}
	}
	for directory := range real {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o755); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(scripttest.Path(directory))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := filepath.Join(directory, entry.Name())
			if _, replaced := files[name]; replaced || real[name] || entry.Name() == ".git" || strings.HasPrefix(entry.Name(), ".env") {
				continue
			}
			if err := os.Symlink(scripttest.Path(name), filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		write(t, path, content)
		if strings.HasSuffix(name, ".sh") {
			if err := os.Chmod(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func write(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t testing.TB, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

var keyFile = regexp.MustCompile(`^--(?:data-file=|from-file=[^=]+=)(.+)$`)

// leavesNoKeyFiles requires every file that carried a secret to a command to be gone.
func leavesNoKeyFiles(t testing.TB, result scripttest.Result) {
	t.Helper()
	for _, c := range result.Calls {
		for _, arg := range c.Args {
			if match := keyFile.FindStringSubmatch(arg); match != nil {
				if _, err := os.Stat(match[1]); !os.IsNotExist(err) {
					t.Errorf("%s left %s behind: %v", c, match[1], err)
				}
			}
		}
	}
}

func operands(c call, valued ...string) []string {
	var words []string
	for i := 0; i < len(c.Args); i++ {
		switch {
		case slices.Contains(valued, c.Args[i]):
			i++
		case !strings.HasPrefix(c.Args[i], "-"):
			words = append(words, c.Args[i])
		}
	}
	return words
}

type secretVersion struct{ state, payload string }

// secretManager keeps versions in memory. A key is project/name.
type secretManager struct {
	secrets  map[string][]secretVersion
	bindings map[string][]string
	address  string
	fail     string
	sealed   string // a secret that exists but may not be read
	labels   map[string]map[string]string
	stuck    bool // accepts the destruction of a version without destroying it
	receipts []string
}

func newSecretManager(values map[string]string) *secretManager {
	manager := &secretManager{secrets: map[string][]secretVersion{}, bindings: map[string][]string{}, address: "10.89.0.11"}
	for name, value := range values {
		manager.secrets[name] = []secretVersion{{"ENABLED", value}}
	}
	return manager
}

func (m *secretManager) latest(name string) string {
	versions := m.secrets[name]
	if len(versions) == 0 || versions[len(versions)-1].state != "ENABLED" {
		return ""
	}
	return versions[len(versions)-1].payload
}

func (m *secretManager) values() map[string]string {
	values := map[string]string{}
	for name := range m.secrets {
		values[name] = m.latest(name)
	}
	return values
}

func (m *secretManager) names(project string) []string {
	var names []string
	for key := range m.secrets {
		if name, found := strings.CutPrefix(key, project+"/"); found {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func printed(t testing.TB, value any) reply {
	raw, err := json.Marshal(value)
	if err != nil {
		t.Error(err)
	}
	return scripttest.Out(string(raw))
}

func (m *secretManager) gcloud(t testing.TB) func(call) reply {
	return func(c call) reply {
		words := operands(c, "--project", "--region")
		line := strings.Join(words, " ")
		if m.fail != "" && strings.HasPrefix(line, m.fail) {
			return scripttest.Fail("PERMISSION_DENIED")
		}
		key := func(name string) string { return c.Flag("--project") + "/" + name }
		payload := func() string {
			if c.Flag("--data-file") == "-" {
				return c.Stdin
			}
			return read(t, c.Flag("--data-file"))
		}
		absent := scripttest.Fail("NOT_FOUND")
		switch {
		case strings.HasPrefix(line, "container clusters get-credentials "):
			return reply{}
		case strings.HasPrefix(line, "sql instances describe "):
			return scripttest.Out(m.address + "\n")
		case line == "secrets list" && c.Flag("--format") == "json":
			secrets := []any{}
			for _, name := range m.names(c.Flag("--project")) {
				secrets = append(secrets, map[string]any{"name": "projects/1/secrets/" + name, "labels": m.labels[name]})
			}
			return printed(t, secrets)
		case line == "secrets list":
			return scripttest.Out(strings.Join(m.names(c.Flag("--project")), "\n") + "\n")
		case strings.HasPrefix(line, "secrets describe "):
			if _, found := m.secrets[key(words[2])]; !found {
				return absent
			}
			return reply{}
		case strings.HasPrefix(line, "secrets create "):
			if _, found := m.secrets[key(words[2])]; found {
				return scripttest.Fail("ALREADY_EXISTS")
			}
			m.secrets[key(words[2])] = []secretVersion{{"ENABLED", payload()}}
			return reply{}
		case strings.HasPrefix(line, "secrets add-iam-policy-binding "):
			m.bindings[key(words[2])] = append(m.bindings[key(words[2])], c.Flag("--member")+" "+c.Flag("--role"))
			return reply{}
		case line == "secrets versions access latest":
			name := key(c.Flag("--secret"))
			if c.Flag("--secret") == m.sealed {
				return scripttest.Fail("PERMISSION_DENIED")
			}
			if m.latest(name) == "" {
				return absent
			}
			return scripttest.Out(m.latest(name))
		case strings.HasPrefix(line, "secrets versions add "):
			m.secrets[key(words[3])] = append(m.secrets[key(words[3])], secretVersion{"ENABLED", payload()})
			return scripttest.Out(fmt.Sprintf("projects/1/secrets/%s/versions/%d\n", words[3], len(m.secrets[key(words[3])])))
		case line == "secrets versions describe latest":
			versions := m.secrets[key(c.Flag("--secret"))]
			if len(versions) == 0 {
				return absent
			}
			return scripttest.Out(versions[len(versions)-1].state + "\n")
		case strings.HasPrefix(line, "secrets get-iam-policy "):
			_, member, _ := strings.Cut(c.Flag("--filter"), "bindings.members=")
			if !slices.Contains(m.bindings[key(words[2])], member+" roles/secretmanager.secretAccessor") {
				return reply{}
			}
			return scripttest.Out(member + "\n")
		case strings.HasPrefix(line, "secrets versions list ") && c.Flag("--format") == "json":
			versions := []any{}
			for i, version := range m.secrets[key(words[3])] {
				versions = append(versions, map[string]any{"name": fmt.Sprintf("projects/1/secrets/%s/versions/%d", words[3], i+1), "state": version.state})
			}
			return printed(t, versions)
		case strings.HasPrefix(line, "storage cp "):
			m.receipts = append(m.receipts, read(t, words[2]))
			return reply{}
		case strings.HasPrefix(line, "secrets versions list "):
			var listing strings.Builder
			for i, version := range m.secrets[key(words[3])] {
				fmt.Fprintf(&listing, "projects/1/secrets/%s/versions/%d\t%s\n", words[3], i+1, version.state)
			}
			return scripttest.Out(listing.String())
		case strings.HasPrefix(line, "secrets versions destroy "), strings.HasPrefix(line, "secrets versions disable "):
			number, err := strconv.Atoi(words[3])
			if err != nil {
				t.Error(err)
				return absent
			}
			if m.stuck {
				return reply{}
			}
			m.secrets[key(c.Flag("--secret"))][number-1].state = map[string]string{"destroy": "DESTROYED", "disable": "DISABLED"}[words[2]]
			return reply{}
		}
		t.Errorf("unexpected gcloud call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

// cluster keeps the Secrets of one namespace. Commands reach the context that was selected last, unless they name one.
type cluster struct {
	context, namespace string
	selected           string
	pinned             bool
	secrets            map[string]map[string]string
	restarted          []string
	fail               string
	drifts             bool   // another session selects its own cluster as soon as this one has checked the selection
	sealed             string // "cluster" and the name of a secret that may not be read
}

var secretKey = regexp.MustCompile(`^jsonpath=\{\.data\.(.+)\}$`)

func (k *cluster) kubectl(t testing.TB) func(call) reply {
	return func(c call) reply {
		words := operands(c, "--context", "--namespace", "-n", "-o", "-f")
		line := strings.Join(words, " ")
		if name, found := strings.CutPrefix(line, "config use-context "); found {
			if !k.pinned {
				k.selected = name
			}
			return reply{}
		}
		if line == "config current-context" {
			selected := k.selected
			if k.drifts {
				k.selected = "another-cluster"
			}
			return scripttest.Out(selected + "\n")
		}
		if context := cmp.Or(c.Flag("--context"), k.selected); context != k.context {
			t.Errorf("reached cluster %q: %s", context, c)
		}
		if k.fail != "" && strings.HasPrefix(line, k.fail) {
			return scripttest.Fail("Forbidden")
		}
		namespace := cmp.Or(c.Flag("-n"), c.Flag("--namespace"))
		switch {
		case line == "cluster-info", strings.HasPrefix(line, "get namespace "):
			return reply{}
		case strings.HasPrefix(line, "rollout restart "):
			k.within(t, c, namespace)
			k.restarted = append(k.restarted, words[2])
			return reply{}
		case strings.HasPrefix(line, "rollout status "), strings.HasPrefix(line, "logs"):
			return reply{}
		case strings.HasPrefix(line, "get secret "):
			k.within(t, c, namespace)
			if k.sealed == "cluster "+words[2] {
				return scripttest.Fail("Forbidden")
			}
			return k.get(c, words[2])
		case strings.HasPrefix(line, "create secret generic "):
			return k.manifest(t, c, words[3], namespace)
		case line == "apply":
			var secret struct {
				Name, Namespace string
				Data            map[string]string
			}
			if err := json.Unmarshal([]byte(c.Stdin), &secret); err != nil {
				return scripttest.Fail("no objects passed to apply")
			}
			if namespace != "" && secret.Namespace != "" && namespace != secret.Namespace {
				return scripttest.Fail("the namespace from the provided object does not match the namespace " + namespace)
			}
			k.within(t, c, cmp.Or(secret.Namespace, namespace))
			k.secrets[secret.Name] = secret.Data
			return reply{}
		}
		t.Errorf("unexpected kubectl call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

func (k *cluster) within(t testing.TB, c call, namespace string) {
	if namespace = cmp.Or(namespace, "default"); namespace != k.namespace {
		t.Errorf("reached namespace %q: %s", namespace, c)
	}
}

func (k *cluster) get(c call, name string) reply {
	secret, found := k.secrets[name]
	if !found {
		if c.Has("--ignore-not-found") {
			return reply{}
		}
		return scripttest.Fail("NotFound")
	}
	if match := secretKey.FindStringSubmatch(c.Flag("-o")); match != nil {
		return scripttest.Out(base64.StdEncoding.EncodeToString([]byte(secret[match[1]])))
	}
	return scripttest.Out("secret/" + name + "\n")
}

func (k *cluster) manifest(t testing.TB, c call, name, namespace string) reply {
	data := map[string]string{}
	for _, arg := range c.Args {
		if literal, found := strings.CutPrefix(arg, "--from-literal="); found {
			key, value, _ := strings.Cut(literal, "=")
			data[key] = value
		}
		if file, found := strings.CutPrefix(arg, "--from-file="); found {
			key, path, _ := strings.Cut(file, "=")
			data[key] = read(t, path)
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm()&0o077 != 0 && !strings.HasSuffix(path, ".pub") {
				t.Errorf("%s/%s came from a file other users can read: %v %v", name, key, info, err)
			}
		}
	}
	raw, err := json.Marshal(map[string]any{"name": name, "namespace": namespace, "data": data})
	if err != nil {
		t.Error(err)
	}
	return scripttest.Out(string(raw))
}

func (k *cluster) snapshot() map[string]map[string]string {
	copied := map[string]map[string]string{}
	for name, data := range k.secrets {
		copied[name] = maps.Clone(data)
	}
	return copied
}
