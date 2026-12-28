package installer

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"gopkg.in/yaml.v3"
)

type (
	call   = scripttest.Call
	reply  = scripttest.Reply
	tools  = map[string]func(call) reply
	object = map[string]any
)

// cluster is a Kubernetes cluster as the installers see it, with the servers that they set up in it.
type cluster struct {
	kubeconfig, context string
	secrets             map[string]map[string]string
	objects             map[string]object
	release             object
	databases           map[string]bool
	chat                map[string]bool
	gitToken            string
	models              map[string]string
	modelOwner          string
	kernel              string            // what dmesg prints in a sandboxed pod, empty when none starts
	volumes             map[string]func() // what deletes the disk of a persistent volume, by handle
	heldVolumes         int               // polls that still find the persistent volumes of a deleted namespace
	stuck               bool              // the namespace does not finish deleting
	claim               func()            // provisions the disks of the release
}

func newCluster(kubeconfig, context string) *cluster {
	return &cluster{kubeconfig: kubeconfig, context: context, kernel: "Starting gVisor...", secrets: map[string]map[string]string{},
		objects: map[string]object{}, databases: map[string]bool{}, chat: map[string]bool{}, volumes: map[string]func(){}}
}

func content(t testing.TB, c call, path string) string {
	if text, substituted := c.Files[path]; substituted {
		return text
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(raw)
}

func encoded(t testing.TB, value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		t.Error(err)
	}
	return string(raw)
}

// decode reads JSON or YAML with the JSON rules for field names.
func decode(t testing.TB, text string, into any) {
	var document any
	if err := yaml.Unmarshal([]byte(text), &document); err != nil {
		t.Errorf("%v in %s", err, text)
	}
	if err := json.Unmarshal([]byte(encoded(t, document)), into); err != nil {
		t.Errorf("%v in %s", err, text)
	}
}

func (k *cluster) secret(t testing.TB, c call, name string) reply {
	data := object{}
	put := func(key, value string) { data[key] = base64.StdEncoding.EncodeToString([]byte(value)) }
	for _, arg := range c.Args {
		flag, rest, _ := strings.Cut(arg, "=")
		key, value, _ := strings.Cut(rest, "=")
		switch flag {
		case "--from-literal":
			put(key, value)
		case "--from-file":
			put(key, content(t, c, value))
		case "--from-env-file":
			for line := range strings.Lines(content(t, c, rest)) {
				key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
				put(key, value)
			}
		}
	}
	return scripttest.Out(encoded(t, object{"kind": "Secret", "metadata": object{"name": name}, "data": data}))
}

func (k *cluster) apply(t testing.TB, manifests string) {
	documents := yaml.NewDecoder(strings.NewReader(manifests))
	for {
		var document object
		if err := documents.Decode(&document); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Errorf("applied %q: %v", manifests, err)
			return
		}
		kind, name := document["kind"].(string), document["metadata"].(object)["name"].(string)
		k.objects[kind+"/"+name] = document
		if kind != "Secret" {
			continue
		}
		k.secrets[name] = map[string]string{}
		data, _ := document["data"].(object)
		for key, value := range data {
			raw, err := base64.StdEncoding.DecodeString(value.(string))
			if err != nil {
				t.Error(err)
			}
			k.secrets[name][key] = string(raw)
		}
	}
}

func (k *cluster) kubectl(t testing.TB) func(call) reply {
	return func(c call) reply {
		if c.Flag("--kubeconfig") != k.kubeconfig || c.Flag("--context") != k.context {
			t.Errorf("reached another cluster: %s", c)
		}
		outer, inside, _ := strings.Cut(strings.Join(c.Args, " "), " -- ")
		words := call{Args: strings.Fields(outer)}.Operands("-n", "-o", "-l", "-c", "-f", "--field-selector")
		words = append(words, "", "")
		switch verb, name := words[0]+" "+words[1], words[2]; {
		case verb == "create namespace":
			return scripttest.Out(encoded(t, object{"kind": "Namespace", "metadata": object{"name": name}}))
		case verb == "create secret":
			return k.secret(t, c, words[3])
		case words[0] == "apply" && c.Flag("-f") == "-":
			k.apply(t, c.Stdin)
		case words[0] == "apply":
			k.apply(t, content(t, c, c.Flag("-f")))
		case verb == "get namespace" && c.Has("--ignore-not-found"):
			if k.objects["Namespace/"+name] == nil {
				return reply{}
			}
			return scripttest.Out("namespace/" + name + "\n")
		case verb == "get secret" && k.secrets[name] == nil, verb == "get namespace" && k.objects["Namespace/"+name] == nil:
			return scripttest.Fail("Error from server (NotFound): " + name + " not found")
		case verb == "get secret" && c.Flag("-o") != "":
			key := strings.TrimSuffix(strings.TrimPrefix(c.Flag("-o"), "jsonpath={.data."), "}")
			return scripttest.Out(base64.StdEncoding.EncodeToString([]byte(k.secrets[name][key])))
		case verb == "get endpointslice":
			return scripttest.Out("192.168.10.20\n192.168.30.40\n")
		case verb == "get service":
			return scripttest.Out("10.100.0.1")
		case verb == "get events":
			return scripttest.Out("no runtime for \"runsc\" is configured\n")
		case verb == "get pv" && strings.Contains(c.Flag("-o"), "volumeHandle"):
			return scripttest.Out(strings.Join(slices.Sorted(maps.Keys(k.volumes)), "\n") + "\n")
		case verb == "get pv" && len(k.objects) == 0 && k.heldVolumes == 0:
			for handle, release := range k.volumes {
				release()
				delete(k.volumes, handle)
			}
		case verb == "get pv":
			k.heldVolumes--
			return scripttest.Out("persistentvolume/pvc-1\n")
		case verb == "delete namespace" && k.stuck:
			return scripttest.Fail("timed out waiting for the condition")
		case verb == "delete namespace":
			clear(k.objects)
			clear(k.secrets)
		case strings.HasPrefix(verb, "run sandbox-check-"):
			if !strings.Contains(c.Flag("--overrides"), `"runtimeClassName":"gvisor"`) || k.kernel == "" {
				return scripttest.Fail("timed out waiting for the condition")
			}
			return scripttest.Out(k.kernel + "\n")
		case strings.HasPrefix(verb, "run psql-"):
			var pod struct {
				Spec struct{ Containers []struct{ Command []string } }
			}
			decode(t, c.Flag("--overrides"), &pod)
			return k.sql(t, call{Args: pod.Spec.Containers[0].Command, Stdin: c.Stdin})
		case verb == "exec statefulset/postgres":
			return k.sql(t, call{Args: c.Args[slices.Index(c.Args, "--")+1:], Stdin: c.Stdin})
		case verb == "exec deploy/mattermost":
			return k.mattermost(strings.TrimPrefix(inside, "/mattermost/bin/mmctl --local --json "))
		case verb == "exec deploy/octogee-gitea":
			return k.gitea(inside)
		}
		return reply{}
	}
}

var writer = regexp.MustCompile(`::bigint, '([a-z-]+)'\)`)

func (k *cluster) sql(t testing.TB, c call) reply {
	switch {
	case strings.Contains(c.Stdin, "SELECT updated_by"):
		return scripttest.Out(k.modelOwner + "\n")
	case strings.Contains(c.Stdin, "INSERT INTO platform.platform_config"):
		for _, arg := range c.Args {
			if value, found := strings.CutPrefix(arg, "value="); found {
				decode(t, value, &k.models)
			}
		}
		k.modelOwner = writer.FindStringSubmatch(c.Stdin)[1]
	default:
		k.databases[c.Flag("-d")] = true
	}
	return reply{}
}

func (k *cluster) mattermost(command string) reply {
	what, _, _ := strings.Cut(command, " ")
	switch {
	case strings.HasPrefix(command, what+" create"):
		k.chat[what] = true
	case strings.HasPrefix(command, "user search") && !k.chat[what]:
		return scripttest.Fail("no user found")
	case strings.HasPrefix(command, what+" search") && !k.chat[what]:
		return scripttest.Out("[]")
	case strings.HasPrefix(command, what+" search"):
		return scripttest.Out(`[{"id":"` + what + `-id", "name": "octogee"}]`)
	case strings.HasPrefix(command, "token generate"):
		return scripttest.Out(`[{"id":"pat-id","token":"chat token"}]`)
	}
	return reply{}
}

func (k *cluster) gitea(command string) reply {
	switch {
	case strings.Contains(command, "generate-access-token"):
		k.gitToken = fmt.Sprintf("git-%d", len(k.gitToken)+1)
		return scripttest.Out(k.gitToken + "\n")
	case strings.Contains(command, "%{http_code}") && strings.HasSuffix(command, "/user") && !strings.Contains(command, "token "+k.gitToken+" "):
		return scripttest.Out("401")
	case strings.Contains(command, "%{http_code}"):
		return scripttest.Out("200")
	}
	return reply{}
}

func merge(into, from object) {
	for key, value := range from {
		below, nested := value.(object)
		if at, exists := into[key].(object); exists && nested {
			merge(at, below)
			continue
		}
		into[key] = value
	}
}

func (k *cluster) helm(t testing.TB) func(call) reply {
	return func(c call) reply {
		if c.Flag("--kubeconfig") != k.kubeconfig || c.Flag("--kube-context") != k.context || !c.Has("upgrade --install octogee") {
			t.Errorf("unexpected call: %s", c)
		}
		k.claim()
		k.release = object{}
		for i, arg := range c.Args {
			if arg == "-f" {
				var values object
				decode(t, content(t, c, c.Args[i+1]), &values)
				merge(k.release, values)
			}
		}
		return reply{}
	}
}

// value reads a release value by its dotted path.
func (k *cluster) value(path ...string) any {
	var at any = k.release
	for _, key := range path {
		below, _ := at.(object)
		at = below[key]
	}
	return at
}

func (k *cluster) snapshot() map[string]map[string]string {
	copied := map[string]map[string]string{}
	for name, data := range k.secrets {
		copied[name] = maps.Clone(data)
	}
	return copied
}
