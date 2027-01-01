package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The two-user test runs the agent, and the code of the gateway and of the edge
// that shares files, against a real Docker with real users on a real home.
// TestBuilderUsersOnARealComputer boots a throwaway computer for it: a
// privileged container with its own Docker, as the VM systemd checks do.
// TestOneHomeTwoUsers then runs inside it, in the agent's own container.
const (
	builderUsersEnv   = "OCTOGEE_BUILDER_USERS"
	builderUsersImage = "octogee-builder-users-test"
	// The computer's own image store holds a copy of its file system under this name.
	builderUsersInner = "builder-users:test"
	edgeOnlySecret    = "EDGE_ONLY_SECRET=held-by-the-edge"

	builderUsersBoot = `
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
  mkdir -p /sys/fs/cgroup/init
  xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || :
  sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers > /sys/fs/cgroup/cgroup.subtree_control
fi
mkdir -p /srv/octogee
truncate -s 2G /home.img
loop=$(losetup -f)
[ -e "$loop" ] || mknod "$loop" b 7 "${loop#/dev/loop}"
# The home of a Builder is on btrfs. A laptop's Docker may not have it.
if mkfs.btrfs -q /home.img && mount -o loop /home.img /srv/octogee; then
  :
elif [ -n "$CI" ]; then
  echo "this runner has no btrfs, the file system of a Builder's home" >&2
  exit 1
else
  mkfs.ext4 -q -F /home.img
  mount -o loop /home.img /srv/octogee
fi
dockerd --iptables=false --ip6tables=false >/var/log/dockerd.log 2>&1 &
for _ in $(seq 100); do docker info >/dev/null 2>&1 && break; sleep 0.2; done
docker info >/dev/null
tar -C / --one-file-system --exclude=./home.img -c . | docker import --change 'CMD ["sleep","infinity"]' - ` + builderUsersInner + ` >/dev/null
`
	// What the boot script of a computer does before it starts the agent.
	builderUsersAgent = `
mkdir -p /srv/octogee/volumes /srv/octogee/tokens /run/octogee /run/octogee-desktop
chmod 0755 /srv/octogee /srv/octogee/volumes
chmod 0700 /srv/octogee/tokens
install -d -o 1000 -g 1000 -m 0700 /run/octogee-desktop-control
printf control > /run/octogee-desktop-control/secret
chown 1000:1000 /run/octogee-desktop-control/secret
chmod 0400 /run/octogee-desktop-control/secret
exec docker run --rm --name octo-gateway-agent --network host --user 0:0 \
  -v /var/run/docker.sock:/var/run/docker.sock -v /srv/octogee:/srv/octogee \
  -v /run/octogee:/run/octogee -v /run/octogee-desktop:/run/octogee-desktop \
  -v /run/octogee-desktop-control:/run/octogee-desktop-control:ro \
  -e ` + builderUsersEnv + `=inside ` + builderUsersInner + ` \
  /tests/agent.test -test.v -test.timeout 10m -test.run '^TestOneHomeTwoUsers$'
`
)

func runCommand(t *testing.T, dir string, env []string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	command.Env = append(os.Environ(), env...)
	out, err := command.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustRun(t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	out, err := runCommand(t, dir, env, name, args...)
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return out
}

func TestBuilderUsersOnARealComputer(t *testing.T) {
	if os.Getenv(builderUsersEnv) != "1" {
		t.Skip("set " + builderUsersEnv + "=1 to boot a computer in a privileged container")
	}
	dockerfile, err := os.ReadFile("two_users.Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	// The image is mostly downloads and the tests are mostly compiling.
	image := make(chan error, 1)
	go func() {
		build := exec.CommandContext(t.Context(), "docker", "build", "-q", "-t", builderUsersImage, "-")
		build.Stdin = strings.NewReader(string(dockerfile))
		out, err := build.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%w\n%s", err, out)
		}
		image <- err
	}()
	files := t.TempDir()
	linux := []string{"GOOS=linux", "CGO_ENABLED=0", "GOARCH=" + mustRun(t, "", nil, "docker", "version", "--format", "{{.Server.Arch}}"), "GOFLAGS="}
	for output, source := range map[string][]string{
		"tests/agent.test":                       {".", "test", "-c", "."},
		"tests/gateway.test":                     {"../gateway-supervisor/go", "test", "-c", "./internal/provisioner"},
		"tests/edge.test":                        {"../gateway-edge/go", "test", "-c", "./internal/edgeroutes"},
		"usr/local/bin/octogee-vm-gateway-agent": {".", "build", "."},
	} {
		mustRun(t, source[0], linux, "go", append(source[1:len(source)-1], "-ldflags=-s -w", "-o", filepath.Join(files, output), source[len(source)-1])...)
	}
	if err := <-image; err != nil {
		t.Fatal(err)
	}
	computer := mustRun(t, "", nil, "docker", "create", "--privileged", "--tmpfs", "/run", "-v", "/var/lib/docker", "-e", "CI="+os.Getenv("CI"), builderUsersImage)
	t.Cleanup(func() {
		if out, err := runCommand(t, "", nil, "docker", "rm", "-f", "-v", computer); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
	})
	mustRun(t, "", nil, "docker", "cp", files+"/.", computer+":/")
	mustRun(t, "", nil, "docker", "start", computer)
	if out, err := runCommand(t, "", nil, "docker", "exec", computer, "sh", "-ec", builderUsersBoot); err != nil {
		logs, _ := runCommand(t, "", nil, "docker", "exec", computer, "tail", "-n", "40", "/var/log/dockerd.log")
		t.Fatalf("the computer did not start: %v\n%s\n%s", err, out, logs)
	}
	// These change owners for real, which only root can do.
	out, err := runCommand(t, "", nil, "docker", "exec", computer, "/tests/agent.test", "-test.v", "-test.run", "Scratch|TestEnsureHostDirOnDisk|TestHomeFsReplaceDirectoryContentsRootSSHOwnership")
	if err != nil {
		t.Errorf("as root: %v\n%s", err, out)
	}
	for _, name := range []string{"TestHomeFsReplaceDirectoryContentsRootSSHOwnership", "TestPrepareScratchVolumesRepairsAChangedRoot", "TestMigrateScratchDirModes"} {
		if !strings.Contains(out, "--- PASS: "+name+" ") {
			t.Errorf("%s did not pass as root", name)
		}
	}
	out, err = runCommand(t, "", nil, "docker", "exec", computer, "sh", "-ec", builderUsersAgent)
	t.Log(out)
	// A test that was skipped inside must not pass here.
	if err != nil || !strings.Contains(out, "--- PASS: TestOneHomeTwoUsers") {
		t.Fatalf("the test inside the computer did not pass: %v", err)
	}
}

// localDocker starts containers of the computer's own image: nothing is pulled,
// and their logs stay with Docker instead of going to Cloud Logging.
type localDocker struct{ DockerEngine }

func (d localDocker) Request(ctx context.Context, method, path string, body any, headers map[string]string) (*DockerResponse, error) {
	if method == http.MethodPost && strings.HasPrefix(path, "/images/create") {
		return &DockerResponse{Status: http.StatusOK, Body: `{"status":"ok"}`}, nil
	}
	if method == http.MethodPost && strings.HasPrefix(path, "/containers/create") {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		var config map[string]any
		if err := json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
		if host, ok := config["HostConfig"].(map[string]any); ok {
			delete(host, "LogConfig")
		}
		body = config
	}
	return d.DockerEngine.Request(ctx, method, path, body, headers)
}

// builderUsersBundle has the folders that the chart gives a Builder's
// containers. Every container sleeps, and the steps run in them with docker exec.
func builderUsersBundle() *GatewayVmRuntimeBundle {
	b := builderWithDesktop("omarchy")
	b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-alice", BuilderSlug: "alice"}
	projects := "projects"
	sleep := []string{"sleep", "infinity"}
	prepare := []string{"sh", "-ec", "mkdir -p /home/node/.openclaw/customers/alice /work/materialized/projects"}
	mount := func(volume, path string) GatewayVmRuntimeMount {
		return GatewayVmRuntimeMount{Volume: volume, MountPath: path}
	}
	token := func(volume, path string) GatewayVmRuntimeMount {
		return GatewayVmRuntimeMount{Volume: volume, MountPath: path, ReadOnly: true}
	}
	shared := []GatewayVmRuntimeMount{
		mount("data", "/home/node"),
		mount("builder-cache", "/work/cache"),
		{Volume: "project-materializations", MountPath: "/work/materialized", SubPath: &projects},
		{Volume: "project-materializations", MountPath: "/home/node/.openclaw/customers/alice/projects", SubPath: &projects},
	}
	b.Volumes = nil
	for _, name := range []string{"data", "secret-resolver", "tmp", "openclaw-device-auth", "desktop-node-state", "desktop-node-identity"} {
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: name, Kind: "emptyDir"})
	}
	for _, name := range []string{"builder-cache", "project-materializations"} {
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: name, Kind: "ephemeral"})
	}
	for _, name := range []string{"gateway-broker-sa-token", "gateway-credential-sa-token", "octogee-api-sa-token", "sidecar-broker-sa-token"} {
		b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: name, Kind: "identityToken", Audience: name})
	}
	b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "k8s-api-token", Kind: "kubernetesApi"})

	b.Init.Image, b.Init.Command = builderUsersInner, &prepare
	b.Init.Mounts = []GatewayVmRuntimeMount{
		shared[0], shared[1], mount("project-materializations", "/work/materialized"), mount("secret-resolver", "/octogee-secret-resolver"),
	}
	for i := range b.Containers {
		b.Containers[i].Image, b.Containers[i].Command = builderUsersInner, &sleep
	}
	b.Containers[0].Mounts = append(append([]GatewayVmRuntimeMount{}, shared...),
		mount("secret-resolver", "/octogee-secret-resolver"),
		token("gateway-broker-sa-token", "/var/run/secrets/octogee-gateway-broker"),
		token("gateway-credential-sa-token", "/var/run/secrets/octogee-gateway-credentials"),
	)
	b.Containers[1].Env["EDGE_ONLY_SECRET"] = strings.TrimPrefix(edgeOnlySecret, "EDGE_ONLY_SECRET=")
	b.Containers[1].Mounts = append(append([]GatewayVmRuntimeMount{}, shared...),
		token("desktop-node-identity", "/run/octogee/desktop-node-identity"),
		mount("tmp", "/tmp"),
		mount("openclaw-device-auth", "/var/run/octogee/openclaw-device-auth"),
		token("octogee-api-sa-token", "/var/run/secrets/octogee-api"),
		token("gateway-credential-sa-token", "/var/run/secrets/octogee-gateway-credentials"),
		token("sidecar-broker-sa-token", "/var/run/secrets/octogee-sidecar-broker"),
		token("k8s-api-token", "/var/run/secrets/kubernetes.io/serviceaccount"),
	)
	b.Containers[2].Mounts = []GatewayVmRuntimeMount{
		mount("desktop-node-state", "/home/node/.openclaw"),
		mount("desktop-node-identity", "/run/octogee/desktop-node-identity"),
	}
	return b
}

// builderComputer drives the agent and the containers of the computer that the
// test runs in.
type builderComputer struct {
	*testing.T
	h     *agentTestHarness
	state VmAgentState
}

func (c *builderComputer) docker(args ...string) (string, error) {
	c.Helper()
	return runCommand(c.T, "", nil, "docker", args...)
}

// host runs a script as root on the computer itself, outside every container.
func (c *builderComputer) host(script string) string {
	c.Helper()
	return mustRun(c.T, "", nil, "docker", "run", "--rm", "--privileged", "--pid", "host", "--network", "none", builderUsersInner,
		"nsenter", "--target", "1", "--mount", "--", "sh", "-ec", script)
}

// converge runs the agent once. A layout of nil lets the agent find out whether
// the edge can have its own user here, as a new agent process does.
func (c *builderComputer) converge(layout *bool) {
	c.Helper()
	c.h.d.edgeUser = layout
	state, err := ConvergeOnce(c.Context(), c.h.d, c.state, nil, nil)
	if err != nil {
		c.Fatalf("the agent could not bring the computer up: %v\n%+v", err, c.h.errs.entries)
	}
	c.state = state
}

func (c *builderComputer) inspect(service, format string) string {
	c.Helper()
	out, err := c.docker("inspect", "--format", format, ContainerName(service))
	if err != nil {
		c.Fatalf("%s: %v\n%s", service, err, out)
	}
	return out
}

// step runs one step of the gateway's or the edge's own test in its container,
// as the user and with the folders that the agent gave that container.
func (c *builderComputer) step(service, name string) {
	c.Helper()
	binary, test := "/tests/gateway.test", "TestGatewayOnAHomeSharedWithTheEdge"
	if service == EdgeContainer {
		binary, test = "/tests/edge.test", "TestEdgeOnAHomeSharedWithTheGateway"
	}
	out, err := c.docker("exec", "-e", builderUsersEnv+"="+name, "-e", "OPENCLAW_DIR=/home/node/.openclaw", "-e", "GATEWAY_ID=b-x", "-e", "GATEWAY_REVISION_ID=b-x",
		ContainerName(service), binary, "-test.v", "-test.run", "^"+test+"$")
	if err != nil || !strings.Contains(out, "--- PASS: "+test) {
		c.Fatalf("%s, step %s, as user %s: %v\n%s", service, name, c.inspect(service, "{{.Config.User}}"), err, out)
	}
	// Git, OpenClaw and the gateway refuse files of another user.
	if out, err := c.docker("exec", ContainerName(service), "sh", "-c", `find /home/node /work/cache /work/materialized ! -user "$(id -u)"`); err != nil || out != "" {
		c.Fatalf("%s sees files that are not its own: %v\n%s", service, err, out)
	}
}

// work is what a person's session does between two starts: the gateway and the
// edge each write to the home, and each uses what the other wrote.
func (c *builderComputer) work(name string) {
	c.Helper()
	c.step(EdgeContainer, name)
	c.step("gateway", "after-edge")
}

func (c *builderComputer) users(want map[string]string) {
	c.Helper()
	for service, user := range want {
		if got := c.inspect(service, "{{.Config.User}}"); got != user {
			c.Fatalf("%s runs as %s, want %s", service, got, user)
		}
	}
}

// edgeEnvironment reads the edge's environment as the desktop's user does: from
// the container that sees every process of the computer.
func (c *builderComputer) edgeEnvironment() (string, error) {
	c.Helper()
	pid := c.inspect(EdgeContainer, "{{.State.Pid}}")
	if out, err := c.docker("exec", ContainerName(GatewayDesktopNodeContainer), "cat", "/proc/"+pid+"/cmdline"); err != nil || !strings.Contains(out, "sleep") {
		c.Fatalf("the desktop's user does not see the edge's process at all: %v\n%s", err, out)
	}
	return c.docker("exec", ContainerName(GatewayDesktopNodeContainer), "cat", "/proc/"+pid+"/environ")
}

// edgeIsClosed checks what the edge's own user is for.
func (c *builderComputer) edgeIsClosed() {
	c.Helper()
	if out, err := c.edgeEnvironment(); err == nil {
		c.Fatalf("the desktop's user read the edge's environment: %s", out)
	}
	for _, path := range []string{"/srv/octogee/volumes/tmp/edge-secret", "/srv/octogee/tokens/octogee-api-sa-token/token", EdgeViewRoot + "/data/.openclaw/system_config.status.json"} {
		if out, err := c.docker("run", "--rm", "--user", RuntimeUID, "--network", "none", "-v", "/srv/octogee:/srv/octogee", "-v", "/run:/run", builderUsersInner, "cat", path); err == nil {
			c.Fatalf("the desktop's user read %s: %s", path, out)
		}
	}
	for path, want := range map[string]string{
		"/var/run/secrets/octogee-api/token":              "id-octogee-api-sa-token",
		"/var/run/secrets/octogee-desktop-control/secret": "control",
		"/tmp/edge-secret":                                "edge only",
	} {
		if out, err := c.docker("exec", ContainerName(EdgeContainer), "cat", path); err != nil || out != want {
			c.Fatalf("the edge reads %s as %q: %v", path, out, err)
		}
	}
	// On disk the home belongs to the person alone. Only the edge's own two
	// folders belong to the edge.
	edgeOwned := c.host(fmt.Sprintf(`find /srv/octogee /var/lib/docker/volumes -maxdepth 4 \( -user %d -o -group %d \) | sort`, EdgeUID, EdgeGID))
	for _, path := range strings.Fields(edgeOwned) {
		if !strings.HasPrefix(path, "/srv/octogee/volumes/tmp") && !strings.HasPrefix(path, "/srv/octogee/volumes/openclaw-device-auth") {
			c.Fatalf("%s belongs to the edge's user on disk; the gateway could not use it", path)
		}
	}
	if !strings.Contains(edgeOwned, "/srv/octogee/volumes/tmp") {
		c.Fatalf("the edge's temporary folder does not belong to it: %s", edgeOwned)
	}
}

// reset gives the next part a computer that never ran.
func (c *builderComputer) reset() {
	c.Helper()
	c.reboot()
	c.host(`
docker volume ls -q | xargs -r docker volume rm >/dev/null
find /srv/octogee -mindepth 1 -maxdepth 1 ! -name volumes ! -name tokens -exec rm -rf {} +
rm -rf /srv/octogee/volumes/* /srv/octogee/tokens/*
`)
}

// reboot leaves what a restart of the computer leaves: no containers, nothing
// under /run, and an agent that starts without its earlier state.
func (c *builderComputer) reboot() {
	c.Helper()
	c.host(`
docker ps -aq --filter name=octogee- | xargs -r docker rm -f >/dev/null
awk '$5 ~ "^` + EdgeViewRoot + `" { print $5 }' /proc/self/mountinfo | sort -r | xargs -r -n1 umount
rm -rf ` + EdgeViewRoot)
	c.state = InitialAgentState()
}

func TestOneHomeTwoUsers(t *testing.T) {
	if os.Getenv(builderUsersEnv) != "inside" {
		t.Skip("runs inside the computer that TestBuilderUsersOnARealComputer boots")
	}
	b := builderUsersBundle()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, nil, nil, nil, nil, "")
	h.d.Engine = localDocker{CreateDockerEngine("/var/run/docker.sock")}
	h.d.Fs = osAgentFs{}
	c := &builderComputer{T: t, h: h}
	one, two := false, (*bool)(nil)
	edgeAlone := map[string]string{"gateway": RuntimeUID, GatewayDesktopNodeContainer: RuntimeUID, EdgeContainer: EdgeRuntimeUID}
	everyoneTheSame := map[string]string{"gateway": RuntimeUID, GatewayDesktopNodeContainer: RuntimeUID, EdgeContainer: RuntimeUID}

	t.Log("a new computer starts with the edge as its own user")
	c.reset()
	c.converge(two)
	c.users(edgeAlone)
	c.step("gateway", "first-start")
	c.work("first-start")
	c.edgeIsClosed()

	t.Log("the computer restarts: the views are gone with /run and a new agent starts")
	c.reboot()
	c.converge(two)
	c.users(edgeAlone)
	c.work("restart")
	c.edgeIsClosed()

	t.Log("an update replaces only the edge: its views are made again while it and the gateway run")
	gateway, edge := c.inspect("gateway", "{{.Id}} {{.State.StartedAt}}"), c.inspect(EdgeContainer, "{{.Id}}")
	b.Containers[1].Env["UPDATED"] = "1"
	c.converge(two)
	if now := c.inspect("gateway", "{{.Id}} {{.State.StartedAt}}"); now != gateway || c.inspect(EdgeContainer, "{{.Id}}") == edge {
		t.Fatalf("want a new edge and the same gateway: gateway %s, was %s", now, gateway)
	}
	c.work("edge-update")
	c.edgeIsClosed()

	t.Log("a link in place of the projects folder does not lead the edge out of its volume")
	volume := c.host(`docker volume inspect --format '{{.Mountpoint}}' "$(docker volume ls -q | grep project-materializations)"`)
	c.host(fmt.Sprintf(`mv %[1]s/projects %[1]s/projects.real && ln -s "$(dirname "$(dirname %[1]s)")" %[1]s/projects`, volume))
	b.Containers[1].Env["UPDATED"] = "2"
	c.h.d.edgeUser = nil
	if _, err := ConvergeOnce(c.Context(), c.h.d, c.state, nil, nil); err == nil || !strings.Contains(err.Error(), "is not the folder projects") {
		t.Fatalf("the edge was started on what a link in its volume points to: %v", err)
	}
	if out, err := c.docker("ps", "--quiet", "--filter", "name="+ContainerName(EdgeContainer)); err != nil || out != "" {
		t.Fatalf("an edge runs although its folder could not be pinned: %v\n%s", err, out)
	}
	c.host(fmt.Sprintf(`rm %[1]s/projects && mv %[1]s/projects.real %[1]s/projects`, volume))
	c.converge(two)
	c.users(edgeAlone)
	c.work("after-link")
	c.edgeIsClosed()

	t.Log("a computer that ran with one user gets the edge's user, and goes back")
	c.reset()
	c.converge(&one)
	c.users(everyoneTheSame)
	c.step("gateway", "first-start")
	c.work("one-user")
	if out, err := c.edgeEnvironment(); err != nil || !strings.Contains(out, edgeOnlySecret) {
		t.Fatalf("with one user the desktop's user is expected to read the edge's environment, or the check above proves nothing: %v\n%s", err, out)
	}
	running := func() string {
		return c.inspect("gateway", "{{.Id}} {{.State.StartedAt}}") + " " + c.inspect(GatewayDesktopNodeContainer, "{{.Id}} {{.State.StartedAt}}")
	}
	before := running()
	c.converge(two)
	c.users(edgeAlone)
	if now := running(); now != before {
		t.Fatalf("the gateway or the desktop was restarted for the edge's user: %s, was %s", now, before)
	}
	c.work("two-users")
	c.edgeIsClosed()

	t.Log("the way back also finishes a change of the edge's folder that was cut short before the folder itself")
	if out, err := c.docker("exec", ContainerName(EdgeContainer), "sh", "-c", "umask 077 && echo kept > /tmp/kept"); err != nil {
		t.Fatalf("the edge could not write to its own folder: %v\n%s", err, out)
	}
	c.host(fmt.Sprintf(`chown %d:%d /srv/octogee/volumes/tmp`, DesktopUID, DesktopGID))
	c.converge(&one)
	c.users(everyoneTheSame)
	if now := running(); now != before {
		t.Fatalf("the gateway or the desktop was restarted on the way back: %s, was %s", now, before)
	}
	if out, err := c.docker("exec", ContainerName(EdgeContainer), "cat", "/tmp/kept"); err != nil || strings.TrimSpace(out) != "kept" {
		t.Fatalf("the edge cannot read what it kept in its own folder: %v\n%s", err, out)
	}
	c.work("back")
	if left := c.host(fmt.Sprintf(`find /srv/octogee /var/lib/docker/volumes \( -user %d -o -group %d \)`, EdgeUID, EdgeGID)); left != "" {
		t.Fatalf("files of the edge's user are left after the way back:\n%s", left)
	}
	fmt.Println("the home's file system:", c.host(`findmnt -no FSTYPE /srv/octogee`))
}
