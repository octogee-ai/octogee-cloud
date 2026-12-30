package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	oldImage  = "registry.invalid/gateway@sha256:old"
	nextImage = "registry.invalid/gateway@sha256:next"
	providers = "registry.example:5000 secret-ref projects/fixture/secrets/registry-pull/versions/3"
)

// machine is a VM whose instance metadata changes one step at a time, each time the boot script waits for a change.
type machine struct {
	*testing.T
	root       string
	attributes map[string]string
	steps      []func()
	down       bool // the metadata server does not answer
	cached     []string
	chain      [][]string // rules of DOCKER-USER
	mounted    bool
	running    bool
	stopped    chan struct{}
	hang       chan struct{} // docker stop answers only after this closes
	env        map[string]string
}

func newMachine(t *testing.T) *machine {
	return &machine{T: t, root: t.TempDir(), stopped: make(chan struct{}), attributes: map[string]string{}, env: map[string]string{}}
}

func (m *machine) path(name string) string { return filepath.Join(m.root, name) }

func (m *machine) bind() {
	m.attributes["gateway-id"], m.attributes["octogee-api-url"] = "b-fixture", "https://api.invalid"
}

func (m *machine) curl(c call) reply {
	url := c.Args[len(c.Args)-1]
	if strings.Contains(url, "wait_for_change=true") {
		if len(m.steps) == 0 {
			m.Error("waits for more metadata changes than the test makes")
			m.attributes = map[string]string{}
		} else {
			m.steps[0]()
			m.steps = m.steps[1:]
		}
		return reply{}
	}
	name := url[strings.LastIndex(url, "/")+1:]
	value, known := m.attributes[name]
	switch {
	case c.Has("-D"):
		return scripttest.Out("HTTP/1.1 200 OK\r\nETag: fixture\r\n")
	case m.down:
		return reply{Exit: 7}
	case name == "id":
		return scripttest.Out("4242")
	case name == "token":
		return scripttest.Out(`{"access_token": "fixture-token"}`)
	case !known && c.Has("-w"):
		return scripttest.Out("not found\n404")
	case !known:
		return reply{Exit: 22}
	case c.Has("-w"):
		return scripttest.Out(value + "\n200")
	}
	return scripttest.Out(value)
}

func (m *machine) docker(c call) reply {
	switch {
	case c.Has("image inspect"):
		if !slices.Contains(m.cached, c.Args[2]) {
			return reply{Exit: 1}
		}
	case c.Args[0] == "pull":
		if c.Getenv("OCTOGEE_REGISTRY_TOKEN") != "fixture-token" {
			m.Error("pulls without the identity of the VM")
		}
		m.cached = append(m.cached, c.Args[2])
	case c.Args[0] == "run":
		m.running = true
		return reply{After: m.stopped}
	case c.Args[0] == "stop":
		if m.hang == nil {
			close(m.stopped)
		}
		return reply{After: m.hang}
	}
	return reply{}
}

func (m *machine) iptables(c call) reply {
	at := slices.Index(c.Args, "DOCKER-USER")
	if at < 1 {
		return reply{Exit: map[bool]int{true: 1}[c.Has("-C")]}
	}
	rest := c.Args[at+1:]
	switch c.Args[at-1] {
	case "-S":
		var rules strings.Builder
		for _, rule := range m.chain {
			rules.WriteString("-A DOCKER-USER " + strings.Join(rule, " ") + "\n")
		}
		return scripttest.Out(rules.String())
	case "-A":
		m.chain = append(m.chain, rest)
	case "-I", "-D":
		position, err := strconv.Atoi(rest[0])
		if err != nil {
			m.Error(err)
			return reply{Exit: 2}
		}
		if c.Args[at-1] == "-I" {
			m.chain = slices.Insert(m.chain, position-1, rest[1:])
		} else {
			m.chain = slices.Delete(m.chain, position-1, position)
		}
	}
	return reply{}
}

func (m *machine) boot() scripttest.Result {
	m.Helper()
	disk := m.path("home-disk")
	nodetest.Write(m, disk, "#!/bin/bash\nexec mount-home\n", 0o700)
	env := map[string]string{
		"OCTO_VM_STATE_ROOT": m.path("state"), "OCTO_ASSIGNMENT_POLL_SECONDS": "0", "OCTO_HOME_DISK_BIN": disk, "OCTO_HOME_DEVICE": m.path("device"),
		"OCTO_GATEWAY_FIREWALL_BIN": source(m, "octo-gateway-firewall"), "OCTOGEE_REGISTRY_CREDENTIALS_FILE": nodetest.File(m, "registry-credentials", providers+"\n"),
	}
	if err := os.Chmod(env["OCTO_GATEWAY_FIREWALL_BIN"], 0o700); err != nil {
		m.Fatal(err)
	}
	for name, value := range m.env {
		env[name] = value
	}
	return scripttest.Script{
		Path: source(m, "octo-gateway-agent", "/usr/local/bin/octo-desktop-control-secret", "control-secret"), Env: env,
		Tools: fakes{
			"curl": m.curl, "docker": m.docker, "iptables": m.iptables, "ufw": quiet, "control-secret": quiet,
			"df": func(call) reply {
				return scripttest.Out("Filesystem 1024-blocks Used Available Capacity Mounted\nfixture 0 0 33554432 0% /\n")
			},
			"mountpoint": func(call) reply { return reply{Exit: map[bool]int{false: 1}[m.mounted]} },
			"mount-home": func(call) reply {
				m.mounted = true
				if err := os.RemoveAll(m.path("state")); err != nil {
					m.Error(err)
				}
				return reply{}
			},
		},
	}.Run(m)
}

func TestWarmMachineRunsItsAgentWhileItIsBound(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.attributes["gateway-image"], m.attributes["octogee-claimed"] = oldImage, "false"
	idle := func(change func()) func() {
		return func() {
			if m.running {
				t.Error("started an agent before the machine was bound")
			}
			change()
		}
	}
	bound := func(change func()) func() {
		return func() {
			select {
			case <-m.stopped:
				t.Error("stopped an agent that is still bound")
			default:
			}
			change()
		}
	}
	m.steps = []func(){
		idle(func() { m.attributes["octogee-claimed"] = "true" }),
		idle(func() { m.attributes["gateway-image"] = nextImage }),
		idle(func() {
			nodetest.Write(t, m.path("device"), "", 0o600)
			m.attributes["cluster-pod-cidr"] = "10.200.0.0/16"
			m.bind()
		}),
		bound(func() { m.down = true }),
		bound(func() {}),
		bound(func() { m.down = false }),
		bound(func() { delete(m.attributes, "gateway-id") }),
	}
	result := m.boot().Succeeded(t)
	result.Ordered(t,
		"iptables -w -I OUTPUT -d 169.254.169.254 -m owner --uid-owner 998 -j REJECT", "--uid-owner 999 -j REJECT", "--uid-owner 1000 -j REJECT",
		"ufw default deny incoming", "ufw allow proto tcp from 10.117.0.0/17 to any port 3001", "ufw --force enable", "iptables -w -I DOCKER-USER 2 -d 169.254.0.0/16 -j REJECT",
		"docker pull -q "+oldImage, "docker pull -q "+nextImage, "docker image rm -- "+oldImage,
		"ufw allow proto tcp from 10.200.0.0/16 to any port 3001", "mount-home", "docker run", "docker stop --time 20 octo-gateway-agent")
	result.Never(t, "prune")
	if pulls := result.Matching("docker pull"); len(pulls) != 2 {
		t.Errorf("pulled %v", pulls)
	}
	if strings.Contains(result.Output(), "fixture-token") {
		t.Error("printed the token")
	}
	for _, message := range []string{"metadata server unreachable; keeping the bound agent", "bootstrap metadata changed; restarting the agent"} {
		if strings.Count(result.Output(), message) != 1 {
			t.Errorf("want one %q in\n%s", message, result.Output())
		}
	}
	for name, mode := range map[string]os.FileMode{"state/tokens": 0o700, "state/volumes": 0o755} {
		if info, err := os.Stat(m.path(name)); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
	run := result.Matching("docker run")[0]
	state := m.path("state")
	if !run.Has("-v "+state+":"+state, "-v /run/octogee-desktop-control:/run/octogee-desktop-control:ro", "-e GATEWAY_ID=b-fixture", "-e OCTOGEE_REGISTRY_CREDENTIALS="+providers) ||
		strings.Contains(run.String(), "/home/octo") || strings.Contains(run.String(), "openshell") {
		t.Errorf("started %s", run)
	}
}

func TestAgentRestartsForANewBinding(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gateway-image", "gateway-id", "octogee-api-url"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			m.attributes["gateway-image"] = oldImage
			m.bind()
			m.steps = []func(){func() { m.attributes[name] += "-updated" }}
			result := m.boot().Succeeded(t)
			result.Ordered(t, "docker rm -f octo-gateway-agent", "docker run", "docker stop")
			if touched := result.Matching("docker rm"); len(touched) != 1 {
				t.Errorf("removed %v", touched)
			}
		})
	}
}

func TestAgentStopIsBoundedWhenDockerHangs(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.attributes["gateway-image"] = oldImage
	m.bind()
	m.hang = make(chan struct{})
	t.Cleanup(func() { close(m.hang); close(m.stopped) })
	m.env["OCTO_AGENT_STOP_TIMEOUT_SECONDS"] = "0.2"
	m.steps = []func(){func() { delete(m.attributes, "gateway-id") }}
	result := m.boot().Succeeded(t)
	if !strings.Contains(result.Output(), "docker stop did not finish within 0.2s; killing the agent client") {
		t.Errorf("no reason in\n%s", result.Output())
	}
}

// The firewall and the acceptance sudo grant have their own Python tests in the image directory.
func TestImageBootPrograms(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	scripttest.Script{Path: python, Args: []string{"-B", "-m", "unittest", "test_firewall", "test_acceptance_sudo"}, Dir: scripttest.Path("desktop/image")}.Run(t).Succeeded(t)
}
