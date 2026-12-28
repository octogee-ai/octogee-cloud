// Package smoke tests that the Kind smokes pass on a working platform and fail on a broken one.
package smoke

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type (
	call   = scripttest.Call
	reply  = scripttest.Reply
	object = map[string]any
)

const (
	shared    = "shared-a"
	model     = "platform-openrouter/meta/muse-ember"
	bootFile  = "/home/node/.openclaw/workspace-identity-boot"
	readyFile = "/home/node/.openclaw/workspace-identity-ready"

	// The smokes' own long sleeps end at once and move the clock instead. The cluster reads how far from $CLOCK.
	clock = `import { writeFileSync } from "node:fs";
const later = globalThis.setTimeout, now = Date.now;
let skipped = 0;
Date.now = () => now() + skipped;
globalThis.setTimeout = (done, ms, ...rest) => ms < 1000 || ms > 10_000 || !new Error().stack.split("\n")[2].includes("/scripts/ops/") ? later(done, ms, ...rest) : later(() => {
  skipped += ms * Number(process.env.SPEED);
  writeFileSync(process.env.CLOCK, String(skipped));
  done(...rest);
}, 0);
`
	// A port-forward reports its port and runs until the smoke stops it. Every other command goes to the cluster.
	kubectl = `#!/bin/bash
[[ " $* " == *" port-forward "* ]] || exec cluster "$@"
port=$(cluster "$@") || exit 1
last=${@: -1}
echo "Forwarding from 127.0.0.1:$port -> ${last#:}"
exec sleep 120
`
)

type user struct {
	id, name, assigned, mounted string
	inspected                   int // how often since its last move; at first it is pending
}

type gateway struct {
	id             string
	isolated       bool
	users          []string // of an isolated gateway's last heartbeat
	heartbeats     int
	up             bool
	starts         int
	starting       int // polls until its container runs
	stopping       int // polls until its pod is gone
	probes         int
	bound          bool // its home claim
	files          map[string]string
	agents         []string // in its configuration since it started
	log, prev, err string
}

type operation struct {
	status string
	steps  []object
	err    any
	polls  int // while it runs
	done   func()
}

type project struct {
	owner, slug string
	archived    bool
	members     []string
	ready       bool
	storeAfter  int // polls until its agent has a store
	file        string
}

type cluster struct {
	*testing.T
	mu         sync.Mutex
	state      string
	ports      map[string]string
	build      string
	pinned     string
	users      []*user
	gateways   []*gateway
	projects   []*project
	operations map[string]*operation
	changes    []string // what the smoke did, in order
	ledger     []object
	services
	speed int
	env   map[string]string

	faults
}

// faults are the ways in which a platform can be broken.
type faults struct {
	ends           map[string]operation // how the operation with this ID ends
	neverReady     int                  // the start after which the identities are never ready
	homeLost       bool
	homeKept       bool // after retirement
	unreadable     bool // marker files
	noStore        string
	keepsArchived  bool
	dropsRestored  bool
	staleAgent     string
	staleHeartbeat bool
	model          func(object) // changes a ledger event
	samePod        bool
	supervisor     string // checksum of the running native provisioner
	garbled        string // the Fleet command whose output is not JSON

	publishedImages bool // gateways do not run the overlaid images

	gatewayLog, previousLog, gatewayError string // of isolated gateways
	sharedLog                             string
	noDiagnostics                         bool
	pods, events, policies                []object
}

func newCluster(t *testing.T) *cluster {
	c := &cluster{T: t, state: filepath.Join(t.TempDir(), "octogee"), ports: map[string]string{}, build: strings.Repeat("a", 40), operations: map[string]*operation{},
		speed: 1, env: map[string]string{}}
	nodetest.Write(t, filepath.Join(c.state, "fleet-config.json"), `{"environments": {"kind": {"adminApiOrigin": "http://localhost:1"}}}`, 0o600)
	nodetest.Write(t, filepath.Join(c.state, "clock"), "0", 0o600)
	c.serve()
	return c
}

func (c *cluster) now() time.Time {
	skipped, _ := os.ReadFile(filepath.Join(c.state, "clock"))
	ms, _ := strconv.Atoi(string(skipped))
	return time.Now().Add(time.Duration(ms) * time.Millisecond)
}

func (c *cluster) did(format string, args ...any) {
	c.changes = append(c.changes, fmt.Sprintf(format, args...))
}

// smoke runs one of the smokes against the cluster.
func (c *cluster) smoke(name string, args ...string) scripttest.Result {
	c.Helper()
	bin := filepath.Join(c.state, "bin")
	nodetest.Write(c, filepath.Join(bin, "kubectl"), kubectl, 0o700)
	env := map[string]string{"PATH": bin + ":" + os.Getenv("PATH"), "NODE_OPTIONS": nodetest.Preload(c, clock), "CLOCK": filepath.Join(c.state, "clock"), "SPEED": strconv.Itoa(c.speed)}
	maps.Copy(env, c.env)
	locked := func(command func(call) reply) func(call) reply {
		return func(request call) reply {
			c.mu.Lock()
			defer c.mu.Unlock()
			return command(request)
		}
	}
	return nodetest.Tool(c, "scripts/ops/"+name+".mjs", scripttest.Script{
		Args: append(args, "--state="+c.state), Env: env,
		Tools: map[string]func(call) reply{"octogee-fleet": locked(c.fleet), "cluster": locked(c.kubectl)},
	})
}

func (c *cluster) answer(value any) reply { return scripttest.Out(nodetest.JSON(c, value)) }

func (c *cluster) user(name string) *user {
	for _, user := range c.users {
		if user.name == name || user.id == name {
			return user
		}
	}
	return &user{}
}

func (c *cluster) gateway(id string) *gateway {
	for _, gateway := range c.gateways {
		if gateway.id == id {
			return gateway
		}
	}
	return nil
}

func (c *cluster) project(slug string) *project {
	for _, project := range c.projects {
		if project.slug == slug {
			return project
		}
	}
	return &project{}
}

func (p *project) agent() string { return "octogee-" + p.owner + "-proj-" + p.slug + "-coach" }

// roster lists the agents of a user's projects that are not archived, and their coach.
func (c *cluster) roster(owner string) []string {
	agents := []string{"octogee-" + owner + "-coach"}
	for _, project := range c.projects {
		if project.owner == owner && !project.archived {
			agents = append(agents, project.agent())
		}
	}
	return agents
}

func (c *cluster) start(g *gateway) {
	owner := g.users[0]
	g.starts++
	g.up, g.bound, g.starting = true, true, 2
	if g.files == nil || c.homeLost {
		g.files = map[string]string{}
	}
	if c.neverReady != g.starts {
		g.files[bootFile] = fmt.Sprintf("%s start %d", g.id, g.starts)
		g.files[readyFile] = g.files[bootFile]
	} else if g.starts == 1 {
		g.files[bootFile] = "started"
	}
	if g.agents == nil || !c.keepsArchived {
		g.agents = c.roster(owner)
	}
	for _, project := range c.projects {
		if project.owner == owner && !project.archived {
			g.files["/home/node/.openclaw/customers/"+owner+"/projects/"+project.slug+"/SOUL.md"] = "generated"
		}
	}
}

// begin starts an operation. A working one is reported as running once.
func (c *cluster) begin(done func()) string {
	id := fmt.Sprintf("op-%d", len(c.operations)+1)
	ends, broken := c.ends[id]
	if !broken {
		ends = operation{status: "succeeded", polls: 1}
	}
	ends.done = done
	c.operations[id] = &ends
	return id
}

func (c *cluster) migrating() bool {
	for _, operation := range c.operations {
		if operation.polls > 0 {
			return true
		}
	}
	return false
}

func (c *cluster) fleet(request call) reply {
	config := nodetest.Decode[struct {
		Environments struct {
			Kind struct{ AdminAPIOrigin string }
		}
	}](c, nodetest.Read(c, request.Getenv("OCTOGEE_FLEET_CONFIG")))
	if config.Environments.Kind.AdminAPIOrigin != "http://127.0.0.1:"+c.ports["glm-controller"] {
		c.Errorf("Fleet uses %s", config.Environments.Kind.AdminAPIOrigin)
	}
	words := request.Operands()
	command, subject := strings.Join(words[:2], " "), ""
	if len(words) > 2 {
		subject = words[2]
	}
	if changes := !slices.Contains([]string{"gateway ls", "user ls", "user inspect", "ops inspect"}, command); changes != request.Has("--apply") {
		c.Errorf("applied: %t for %s", request.Has("--apply"), request)
	} else if changes && command != "user issue-passwords" {
		c.did("%s", strings.TrimSuffix(strings.TrimPrefix(strings.Join(request.Args, " "), "--env=kind "), " --apply --format=json"))
	}
	respond := func(response object) reply { return c.answer(object{"dryRun": false, "response": response}) }
	if command == c.garbled {
		return scripttest.Out("chat secret of " + subject)
	}
	switch command {
	case "gateway ls":
		return c.answer(object{"gateways": c.listing()})
	case "gateway add":
		c.gateways = append(c.gateways, &gateway{id: request.Flag("--id"), up: true, starts: 1})
		return respond(nil)
	case "user ls":
		users := []object{}
		for _, user := range c.users {
			users = append(users, object{"id": user.id, "name": user.name, "assignedGatewayId": user.assigned})
		}
		return c.answer(object{"users": users})
	case "user add":
		if request.Flag("--email") != subject+"@example.com" {
			c.Errorf("added %s", request)
		}
		c.users = append(c.users, &user{id: "uid-" + subject, name: subject})
		return respond(nil)
	case "user assign":
		user := c.user(subject)
		if c.gateway(request.Flag("--to")).heartbeats < 2 {
			c.Errorf("assigned %s before the release of %s was live", subject, request.Flag("--to"))
		}
		user.assigned, user.mounted = request.Flag("--to"), request.Flag("--to")
		return respond(nil)
	case "user inspect":
		user, status := c.user(subject), "complete"
		if user.inspected++; user.inspected == 1 {
			status = "pending"
		}
		return c.answer(object{"user": object{"id": user.id, "name": user.name, "provisioningStatus": status, "mountedGatewayId": user.mounted}})
	case "user issue-passwords":
		return respond(object{"chat": object{"username": subject, "password": "chat secret of " + subject}, "git": object{"username": "ws-" + subject, "password": "git secret of " + subject}})
	case "sizing set":
		profile := nodetest.JSON(c, nodetest.Decode[any](c, nodetest.Read(c, request.Flag("--file"))))
		if profile != `{"computer":{"homeSizeGiB":2,"runtime":"cluster"},"fallbackStorageGb":null,"isolation":"isolated","sizingTier":"s"}` {
			c.Errorf("set the profile %s", profile)
		}
		return respond(nil)
	case "user migrate":
		return c.migrate(request, c.user(subject), respond)
	case "ops inspect":
		operation := c.operations[subject]
		answer := object{"id": subject, "createdAt": c.now().UnixMilli(), "status": operation.status, "steps": append([]object{}, operation.steps...), "error": operation.err}
		if operation.polls > 0 {
			operation.polls--
			answer["status"], answer["steps"] = "running", []object{{"name": "import", "status": "succeeded"}, {"name": "cutover", "status": "running"}}
		} else if operation.status == "succeeded" && operation.done != nil {
			operation.done()
			operation.done = nil
		}
		return c.answer(object{"operation": answer})
	}

	g := c.gateway(subject)
	switch {
	case g == nil:
		return scripttest.Fail("no gateway " + subject)
	case c.migrating():
		return scripttest.Fail("user migration is in flight for gateway " + subject)
	case command == "gateway park":
		g.up, g.stopping = false, 1
	case command == "gateway resume":
		c.start(g)
	case command == "gateway retire" && len(g.users) > 0:
		return scripttest.Fail("gateway " + subject + " still has mounted users")
	case command == "gateway retire":
		// A failed retirement can still have removed the pod and the home.
		g.up, g.bound = false, c.homeKept
		return respond(object{"operationId": c.begin(nil)})
	default:
		c.Errorf("unexpected: %s", request)
	}
	return respond(nil)
}

func (c *cluster) migrate(request call, u *user, respond func(object) reply) reply {
	if target := request.Flag("--to"); target != "" {
		source := c.gateway(u.mounted)
		return respond(object{"operationId": c.begin(func() {
			u.mounted, u.inspected = target, 0
			source.heartbeats = -2 // its next heartbeat still lists the user
		})})
	}
	if request.Flag("--to-isolated") != "pod-s" {
		c.Errorf("migrated with %s", request)
	}
	for _, project := range c.projects {
		if project.owner == u.name && project.storeAfter > 0 {
			c.Errorf("moved %s before %s had a store", u.name, project.slug)
		}
	}
	g := &gateway{id: fmt.Sprintf("b-%s-%d", u.name, len(c.gateways)), isolated: true, users: []string{u.name}, log: c.gatewayLog, prev: c.previousLog, err: c.gatewayError}
	c.gateways = append(c.gateways, g)
	c.start(g)
	return respond(object{"gatewayId": g.id, "operationId": c.begin(func() { u.mounted, u.inspected = g.id, 0 })})
}

func (c *cluster) listing() []object {
	gateways := []object{}
	for _, g := range c.gateways {
		if g.heartbeats++; g.heartbeats == 0 {
			g.users = nil
		}
		mounted, live, heartbeat := append([]string{}, g.users...), 1, c.now()
		if !g.isolated {
			for _, user := range c.users {
				if user.mounted == g.id {
					mounted = append(mounted, user.name)
				}
			}
			if g.heartbeats == 1 {
				live = 0
			}
		}
		if c.staleHeartbeat {
			heartbeat = time.UnixMilli(0)
		}
		gateways = append(gateways, object{
			"gatewayId": g.id, "status": "ready", "desiredRelease": 1, "liveRelease": live, "imageTag": c.build[:7], "mountedUsers": mounted,
			"lastHeartbeatAt": heartbeat.UTC().Format("2006-01-02T15:04:05.000Z"), "lastError": object{"message": g.err},
		})
	}
	return gateways
}

func (c *cluster) kubectl(request call) reply {
	if request.Flag("--kubeconfig") != filepath.Join(c.state, "kubeconfig") || request.Flag("--context") != "kind-octogee" || !request.Has("-n octogee-local") {
		c.Errorf("another cluster: %s", request)
	}
	named := func(prefix string) *gateway {
		_, rest, _ := strings.Cut(request.String(), prefix)
		if g := c.gateway(strings.TrimSuffix(strings.Fields(rest + " none")[0], "-data")); g != nil {
			return g
		}
		return &gateway{}
	}
	switch {
	case request.Has("port-forward"):
		return scripttest.Out(c.ports[strings.TrimPrefix(request.Args[len(request.Args)-2], "svc/")])
	case request.Has("statefulset/postgres"):
		return c.sql(request)
	case request.Has("exec", "gitea admin user must-change-password --unset"), request.Has("rollout status"):
		return reply{}
	case request.Has("exec", "/bin/sh -ec"):
		if named("exec ").probes%2 != 0 {
			return reply{} // its container is not ready
		}
		return scripttest.Out(c.supervisor + "\n")
	case request.Has("exec"):
		return c.file(request, named("deployment/octogee-gateway-"))
	case request.Has("logs", "--previous"):
		return scripttest.Out(named("deployment/octogee-gateway-").prev)
	case request.Has("logs"):
		if g := named("deployment/octogee-gateway-"); g.isolated {
			return scripttest.Out(g.log)
		}
		return scripttest.Out(c.sharedLog)
	case request.Has("get deployment glm-controller"):
		return scripttest.Out(c.build)
	case request.Has("get pvc"):
		if named("octogee-gateway-").bound {
			return scripttest.Out("Bound")
		}
		return reply{}
	case c.noDiagnostics && request.Has("-o json"):
		return scripttest.Fail("connection refused")
	case request.Has("get networkpolicies"):
		return c.answer(object{"items": append([]object{}, c.policies...)})
	case request.Has("get events"):
		_, name, _ := strings.Cut(request.String(), "involvedObject.name=")
		events := slices.DeleteFunc(append([]object{}, c.events...), func(event object) bool {
			return event["involvedObject"].(object)["name"] != strings.Fields(name)[0]
		})
		return c.answer(object{"items": events})
	case request.Has("get pods"):
		return c.pod(request, named("gateway-instance="))
	}
	c.Errorf("unexpected: %s", request)
	return reply{Exit: 1}
}

func (c *cluster) pod(request call, g *gateway) reply {
	switch {
	case request.Has("-o name"):
		if g.up || g.stopping > 0 {
			g.stopping--
			return scripttest.Out("pod/" + g.id + "\n")
		}
		return reply{}
	case request.Has("-o json") && c.pods != nil:
		return c.answer(object{"items": c.pods})
	case request.Has("-o json"):
		image, digest, start := "octogee-gateway", "4", g.starts
		if g.isolated {
			image, digest = "octogee-gateway-builder", "5"
		}
		if c.publishedImages {
			digest = "1"
		}
		if c.samePod {
			start = 1
		}
		g.probes++
		return c.answer(object{"items": []object{{
			"metadata": object{"name": g.id, "uid": fmt.Sprintf("%s-%d", g.id, start)},
			"spec":     object{"containers": []object{{"name": "gateway", "image": "localhost:5001/octogee/" + image + ":aaaaaaa@sha256:" + strings.Repeat(digest, 64)}}},
			"status":   object{"containerStatuses": []object{{"name": "gateway", "ready": g.probes%2 == 0, "restartCount": 0}}},
		}}})
	case !g.up:
		return reply{}
	case g.starting > 0:
		g.starting--
		return reply{}
	}
	return scripttest.Out("2026-11-14T03:51:58Z")
}

// file serves the reads and writes of a gateway's home.
func (c *cluster) file(request call, g *gateway) reply {
	script, path := request.Args[len(request.Args)-3], request.Args[len(request.Args)-1]
	content, present := g.files[path]
	switch {
	case strings.HasSuffix(path, "/openclaw.json"):
		agents := g.agents
		if g.isolated != strings.Contains(path, "/system_config/") {
			c.Errorf("read %s of %s", path, g.id)
		} else if !g.isolated {
			for _, user := range c.users {
				if user.mounted == g.id {
					agents = append(agents, c.roster(user.name)...)
				}
			}
			if c.dropsRestored && slices.Contains(c.changes, "restored") {
				agents = slices.DeleteFunc(agents, func(agent string) bool { return strings.Contains(agent, "-harbor") })
			}
		}
		entries := object{}
		for _, agent := range agents {
			entries[agent] = object{}
		}
		return scripttest.Out("present" + nodetest.JSON(c, object{"agents": object{"entries": entries}}))
	case strings.HasPrefix(script, "cat >"):
		g.files[path] = request.Stdin
		return reply{}
	case strings.HasPrefix(script, "test -f") && present:
		c.did("removed %s", path)
		delete(g.files, path)
		return reply{}
	case strings.HasPrefix(script, "test -f"):
		return reply{Exit: 1}
	case c.unreadable:
		return scripttest.Fail("unable to upgrade connection: token=exec-secret")
	case !present:
		return scripttest.Out("absent")
	}
	return scripttest.Out("present" + content)
}

func (c *cluster) sql(request call) reply {
	variables := map[string]string{}
	for i, arg := range request.Args {
		if name, value, set := strings.Cut(arg, "="); set && i > 0 && request.Args[i-1] == "-v" {
			variables[name] = value
		}
	}
	query := request.Stdin
	switch {
	case strings.Contains(query, "INSERT INTO platform.platform_config"):
		c.pinned = variables["value"]
	case strings.Contains(query, "platform.model_broker_usage_events"):
		since, err := strconv.ParseInt(variables["since"], 10, 64)
		if err != nil {
			c.Error(err)
		}
		var rows strings.Builder
		for _, event := range c.ledger {
			if event["createdAt"].(int64) >= since && (event["owner"] == variables["owner"] || event["gatewayId"] == variables["gateway"]) {
				rows.WriteString(nodetest.JSON(c, event) + "\n")
			}
		}
		return scripttest.Out(rows.String())
	case strings.Contains(query, "platform.gateway_assignments"):
		if c.staleAgent != "" && strings.Contains(variables["agent"], c.staleAgent) || c.user(variables["uid"]).mounted != variables["gateway"] {
			return scripttest.Out("0\n")
		}
		return scripttest.Out("1\n")
	case strings.Contains(query, "platform.agent_stores"):
		for _, project := range c.projects {
			if project.agent() != variables["agent"] || c.noStore != "" && strings.HasPrefix(project.slug, c.noStore) {
				continue
			}
			if project.storeAfter == 0 {
				return scripttest.Out(shared + "\n")
			}
			project.storeAfter--
		}
	case strings.Contains(query, "commercial_lifecycle_status = 'archived'"):
		c.project(variables["project"]).archived = true
		c.did("archived")
	case strings.Contains(query, "commercial_lifecycle_status = 'active'"):
		c.project(variables["project"]).archived = false
		c.did("restored")
	default:
		c.Errorf("unexpected query: %s", query)
	}
	return reply{}
}
