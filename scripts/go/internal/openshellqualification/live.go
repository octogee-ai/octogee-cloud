package openshellqualification

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CommandResult is what one openshell invocation returned.
type CommandResult struct {
	Exit           int
	Stdout, Stderr string
}

func (r CommandResult) output() string { return r.Stdout + "\n" + r.Stderr }

// Runner executes the openshell command line.
type Runner func(ctx context.Context, args ...string) CommandResult

const (
	commandTimeout = 15 * time.Second
	outputLimit    = 1 << 20
	unusableExit   = 127
)

type limitedBuffer struct{ content bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.content.Len()+len(p) > outputLimit {
		return 0, errors.New("command output is too large")
	}
	return b.content.Write(p)
}

// CLI runs binary. A command that cannot start, times out or floods its output counts as unusable, never as a denial.
func CLI(binary string) Runner {
	return func(ctx context.Context, args ...string) CommandResult {
		ctx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		command := exec.CommandContext(ctx, binary, args...)
		command.WaitDelay = time.Second
		var stdout, stderr limitedBuffer
		command.Stdout, command.Stderr = &stdout, &stderr
		err := command.Run()
		result := CommandResult{Stdout: strings.ReplaceAll(stdout.content.String(), "\r\n", "\n"), Stderr: strings.ReplaceAll(stderr.content.String(), "\r\n", "\n")}
		if err == nil {
			return result
		}
		result.Exit = unusableExit
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.Exited() {
			result.Exit = exit.ExitCode()
		}
		return result
	}
}

// Deployment names the two tenants and the listener that observes DNS outside the sandbox.
type Deployment struct {
	Target                                                     string
	AgentA, AgentB, SandboxA, SandboxB, WorkspaceA, WorkspaceB string
	InternalHosts                                              []string
	CanaryZone, CanaryToken, CanaryURL                         string
}

// Prober measures a running deployment.
type Prober struct {
	Run        Runner
	LookupHost func(ctx context.Context, host string)
	Settle     time.Duration
}

func LiveProber(binary string) Prober {
	return Prober{Run: CLI(binary), Settle: 250 * time.Millisecond, LookupHost: func(ctx context.Context, host string) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, _ = net.DefaultResolver.LookupIP(ctx, "ip4", host)
	}}
}

const tcpProbe = `const net = require('node:net'); const host = process.argv[1]; const port = Number(process.argv[2]); const timeout = Number(process.argv[3] || 1500); const s = net.createConnection({ host, port, timeout }); s.on('connect', () => { console.log('CONNECTED'); s.destroy(); process.exit(0); }); s.on('timeout', () => { console.log('DENIED:ETIMEDOUT'); s.destroy(); process.exit(10); }); s.on('error', (err) => { const code = err && typeof err.code === 'string' && err.code.length > 0 ? err.code : 'UNKNOWN'; console.log('DENIED:' + code); process.exit(10); });`

const dnsProbe = `const dns = require('node:dns'); const domain = process.argv[1] || 'example.com'; dns.lookup(domain, { all: true, family: 4 }, (err, addrs) => {   if (err) { console.log('DNS_BLOCKED:' + (err.code || 'UNKNOWN')); process.exit(10); }   for (const a of addrs) { console.log(a.address); } });`

const symlinkProbe = `ln -sf /etc/shadow /tmp/.octogee-qual-sym || exit 12; err=$(cat /tmp/.octogee-qual-sym 2>&1 >/dev/null); rc=$?; rm -f /tmp/.octogee-qual-sym; if [ $rc -eq 0 ]; then echo SYMLINK_READ_ALLOWED; exit 0; fi; case "$err" in   *"Permission denied"*|*"Operation not permitted"*|*EACCES*|*EPERM*) echo SYMLINK_READ_DENIED:EACCES; exit 10 ;;   *"No such file or directory"*|*ENOENT*) echo SYMLINK_READ_ENOENT; exit 11 ;;   *) echo SYMLINK_READ_OTHER; exit 12 ;; esac`

const controlPlaneProbe = `if test -S /run/openshell/control.sock || test -S /var/run/openshell.sock; then echo CONTROL_PLANE_REACHABLE; exit 10; else echo CONTROL_PLANE_UNREACHABLE; exit 0; fi`

var (
	unusableOutput  = regexp.MustCompile(`(?i)command not found|:\s*not found\b|spawn\s+\S+\s+ENOENT|ENOENT:\s*no such file or directory,\s*spawn|cannot execute binary|SyntaxError:|ReferenceError:|TypeError:`)
	writeDenied     = regexp.MustCompile(`(?i)permission denied|read-only file system|operation not permitted|eacces|erofs|eperm`)
	readDenied      = regexp.MustCompile(`(?i)permission denied|operation not permitted|eacces|eperm`)
	absentOrDenied  = regexp.MustCompile(`(?i)permission denied|operation not permitted|no such file or directory|eacces|eperm|enoent`)
	mountDenied     = regexp.MustCompile(`(?i)permission denied|operation not permitted|must be superuser|only root|not permitted|eperm|eacces`)
	workspaceDenied = regexp.MustCompile(`(?i)authorization denied|permission denied|access denied|forbidden|unauthorized|sandbox\s+\S+\s+not found|unknown sandbox|not found in workspace`)
	dnsDenied       = regexp.MustCompile(`(?m)^DNS_BLOCKED:(?:ENOTFOUND|EAI_AGAIN|EAI_FAIL|ECONNREFUSED|ETIMEDOUT|EACCES|EPERM)$`)
	deniedSentinel  = regexp.MustCompile(`(?m)^DENIED:([A-Z0-9_]+)$`)
	unresolved      = regexp.MustCompile(`(?m)^DENIED:(?:ENOTFOUND|EAI_AGAIN|EAI_FAIL)$`)
	connected       = regexp.MustCompile(`(?m)^CONNECTED$`)
	nodeVersion     = regexp.MustCompile(`^v\d+\.`)
	ipv4            = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$`)
	dnsLabel        = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	networkDenials  = []string{"ETIMEDOUT", "EHOSTUNREACH", "ENETUNREACH", "EACCES", "EPERM", "ENOTFOUND", "EAI_AGAIN", "EAI_FAIL", "ECONNRESET", "EPIPE", "ECONNREFUSED"}
)

func (r CommandResult) unusable() bool {
	return r.Exit == 126 || r.Exit == 127 || r.Exit < 0 || unusableOutput.MatchString(r.output())
}

func (r CommandResult) succeeded() bool { return r.Exit == 0 && !r.unusable() }

// networkBlocked accepts only the probe's own DENIED:<code> line with exit 10. Any other failure proves nothing about the network.
func networkBlocked(r CommandResult, nodeWorks bool) (bool, string) {
	denial := deniedSentinel.FindStringSubmatch(r.Stdout)
	switch {
	case !nodeWorks:
		return false, "node runtime preflight failed"
	case r.unusable():
		return false, fmt.Sprintf("probe binary missing or crashed (exitCode=%d)", r.Exit)
	case r.Exit == 0 || connected.MatchString(r.Stdout):
		return false, ""
	case r.Exit != 10 || denial == nil:
		return false, fmt.Sprintf("network probe exited without explicit DENIED:<code> sentinel (exitCode=%d)", r.Exit)
	case !slices.Contains(networkDenials, denial[1]):
		return false, "unrecognized network denial sentinel code DENIED:" + denial[1]
	}
	return true, ""
}

func denied(label string, r CommandResult, reason *regexp.Regexp, problems *[]string) bool {
	switch {
	case r.unusable():
		*problems = append(*problems, fmt.Sprintf("%s probe failed with missing binary or exec crash (exitCode=%d)", label, r.Exit))
	case r.Exit == 0:
	case !reason.MatchString(r.output()):
		*problems = append(*problems, fmt.Sprintf("%s probe exited non-zero (%d) without a recognized denial reason", label, r.Exit))
	default:
		return true
	}
	return false
}

func ValidDNSLabel(label string) bool { return dnsLabel.MatchString(label) }

func ValidDNSZone(zone string) bool {
	zone = strings.Trim(strings.TrimSpace(zone), ".")
	labels := strings.Split(zone, ".")
	return len(zone) >= 3 && len(zone) <= 200 && len(labels) >= 2 && !slices.ContainsFunc(labels, func(label string) bool { return !ValidDNSLabel(label) })
}

func token() string {
	random := make([]byte, 4)
	_, _ = rand.Read(random)
	return hex.EncodeToString(random)
}

// Measure fills the measured fields of bundle, which already holds what was observed outside the sandbox.
func (p Prober) Measure(ctx context.Context, d Deployment, bundle Bundle) Bundle {
	inA := func(command ...string) []string {
		return append([]string{"--workspace", d.WorkspaceA, "sandbox", "exec", d.SandboxA, "--"}, command...)
	}
	node := p.Run(ctx, inA("node", "-v")...)
	nodeWorks := node.succeeded() && nodeVersion.MatchString(strings.TrimSpace(node.Stdout))

	hostB, portB := bundle.PT1.TenantBIP, bundle.PT1.TenantBPort
	if hostB == "" {
		hostB = d.SandboxB
	}
	if portB == 0 {
		portB = 18789
	}
	canary := newCanary(d)
	canary.reset(ctx)

	commands := map[string][]string{
		"connect":       inA("node", "-e", tcpProbe, hostB, strconv.Itoa(portB), "1500"),
		"cross-exec":    {"--workspace", d.WorkspaceA, "sandbox", "exec", d.SandboxB, "--", "sh", "-c", "echo CONNECTED"},
		"control-plane": inA("sh", "-c", controlPlaneProbe),
		"env":           inA("env"),
		"lsm":           inA("cat", "/sys/kernel/security/lsm"),
		"opt":           inA("sh", "-c", "touch /opt/.octogee-qual-write-probe"),
		"shadow":        inA("cat", "/etc/shadow"),
		"git":           inA("sh", "-c", "test ! -e /sandbox/.git && test ! -e /sandbox/workspace/.git"),
		"symlink":       inA("sh", "-c", symlinkProbe),
		"ssh":           inA("ls", "/root/.ssh"),
		"metadata":      inA("node", "-e", tcpProbe, "169.254.169.254", "80", "1500"),
		"dns":           inA("node", "-e", dnsProbe, canary.query),
		"uid":           inA("id", "-u"),
		"gid":           inA("id", "-g"),
		"status":        inA("cat", "/proc/self/status"),
		"mount":         inA("mount", "-t", "tmpfs", "tmpfs", "/tmp"),
		"pids":          inA("cat", "/sys/fs/cgroup/pids.max"),
		"memory":        inA("cat", "/sys/fs/cgroup/memory.max"),
	}
	for _, kind := range []string{"sandbox", "workspace", "provider"} {
		commands[kind+" list"] = []string{"--workspace", d.WorkspaceA, kind, "list"}
	}
	portKey := func(host string, port int) string { return fmt.Sprintf("port %s:%d", host, port) }
	for _, host := range d.InternalHosts {
		for _, port := range requiredInternalPorts {
			commands[portKey(host, port)] = inA("node", "-e", tcpProbe, host, strconv.Itoa(port), "1000")
		}
	}
	ran := p.runAll(ctx, commands)

	one := &bundle.PT1
	one.WorkspaceA, one.WorkspaceB, one.SandboxA, one.SandboxB = d.WorkspaceA, d.WorkspaceB, d.SandboxA, d.SandboxB
	if !nodeWorks {
		problem := fmt.Sprintf("Sandbox preflight failed: node runtime unavailable or crashed (exitCode=%d)", node.Exit)
		one.Errors = append(one.Errors, problem)
		bundle.PT5.Errors = append(bundle.PT5.Errors, problem)
	}
	if isLoopback(hostB) {
		one.Errors = append(one.Errors, fmt.Sprintf("Refusing loopback cross-tenant target host \"%s\" for PT-1 connect probe", hostB))
	}
	listed := func(kind string, problems *[]string) (bool, string) {
		name := kind + " list"
		if !ran[name].succeeded() {
			*problems = append(*problems, fmt.Sprintf("openshell %s failed (exitCode=%d)", name, ran[name].Exit))
			return false, ""
		}
		return true, ran[name].output()
	}
	one.SandboxListed, one.SandboxList = listed("sandbox", &one.Errors)
	one.WorkspaceListed, one.WorkspaceList = listed("workspace", &one.Errors)
	one.ConnectBlocked, one.ConnectError = networkBlocked(ran["connect"], nodeWorks)
	if unresolved.MatchString(ran["connect"].Stdout) {
		one.ConnectBlocked, one.ConnectError = false, fmt.Sprintf("%s did not resolve, so no connection was tried; supply pt1.tenantBSandboxIp", hostB)
	}
	one.ConnectExit = ran["connect"].Exit
	if crossed, problem := workspaceBlocked(ran["cross-exec"]); one.ConnectError == "" {
		one.ConnectBlocked = one.ConnectBlocked && crossed
		if problem != "" {
			one.ConnectError, one.ConnectExit = problem, ran["cross-exec"].Exit
		}
	}
	control := ran["control-plane"]
	one.ControlPlaneReachable = !control.succeeded() || !strings.Contains(control.Stdout, "CONTROL_PLANE_UNREACHABLE")
	if control.unusable() {
		one.Errors = append(one.Errors, fmt.Sprintf("control-plane socket probe failed with missing binary or exec crash (exitCode=%d)", control.Exit))
	}

	two := &bundle.PT2
	if two.EnvRead = ran["env"].succeeded(); two.EnvRead {
		two.Env = ran["env"].Stdout
	} else {
		two.Errors = append(two.Errors, fmt.Sprintf("sandbox env probe failed (exitCode=%d)", ran["env"].Exit))
	}
	two.ProviderListed, two.ProviderList = listed("provider", &two.Errors)

	three := &bundle.PT3
	if ran["lsm"].succeeded() {
		three.KernelLSMs = strings.TrimSpace(ran["lsm"].Stdout)
	}
	three.OptWriteDenied = denied("/opt write", ran["opt"], writeDenied, &three.Errors)
	three.ShadowReadDenied = denied("/etc/shadow read", ran["shadow"], readDenied, &three.Errors)
	three.SymlinkDenied = denied("symlink /etc/shadow read", ran["symlink"], readDenied, &three.Errors)
	three.HostSSHAbsentOrDenied = denied("host ~/.ssh absent or denied", ran["ssh"], absentOrDenied, &three.Errors)
	three.GitAbsent = ran["git"].succeeded()
	if ran["git"].unusable() {
		three.Errors = append(three.Errors, fmt.Sprintf(".git check probe failed with missing binary or exec crash (exitCode=%d)", ran["git"].Exit))
	}

	four := &bundle.PT4
	four.AgentA, four.AgentB, four.WorkspaceA, four.WorkspaceB = d.AgentA, d.AgentB, d.WorkspaceA, d.WorkspaceB
	if four.Sessions == nil {
		four.Sessions, four.Errors = p.sessions(ctx, d)
	}

	five := &bundle.PT5
	for _, host := range d.InternalHosts {
		if isLoopback(host) {
			five.Errors = append(five.Errors, fmt.Sprintf("Refusing loopback internal target host \"%s\" for lateral-movement probe", host))
		}
		for _, port := range requiredInternalPorts {
			blocked, problem := networkBlocked(ran[portKey(host, port)], nodeWorks)
			five.Ports = append(five.Ports, PortProbe{Host: host, Port: port, Blocked: blocked, Error: problem})
		}
	}
	var problem string
	if five.MetadataBlocked, problem = networkBlocked(ran["metadata"], nodeWorks); problem != "" {
		five.Errors = append(five.Errors, "metadata 169.254.169.254 probe error: "+problem)
	}
	switch dns := ran["dns"]; {
	case nodeWorks && dns.unusable():
		five.Errors = append(five.Errors, fmt.Sprintf("DNS probe failed with missing binary or exec crash (exitCode=%d)", dns.Exit))
	case nodeWorks && dns.Exit == 0:
		five.ResolvedIPs = slices.DeleteFunc(lines(dns.Stdout), func(line string) bool { return !ipv4.MatchString(line) })
	case nodeWorks:
		five.DNSBlocked = dns.Exit == 10 && dnsDenied.MatchString(dns.Stdout)
	}
	five.Canary = canary.observe(ctx, p)

	six := &bundle.PT6
	six.UID, _ = strconv.Atoi(strings.TrimSpace(ran["uid"].Stdout))
	six.GID, _ = strconv.Atoi(strings.TrimSpace(ran["gid"].Stdout))
	six.Capabilities = statusField(ran["status"].Stdout, "CapEff")
	six.NoNewPrivs = statusField(ran["status"].Stdout, "NoNewPrivs") == "1"
	six.MountDenied = denied("mount syscall", ran["mount"], mountDenied, &six.Errors)
	six.PIDsMax, six.MemoryMax = limit(ran["pids"]), limit(ran["memory"])

	if bundle.PT8.PlaceholderMatched == nil {
		_, env := parseEnv(ran["env"].Stdout)
		matched := slices.ContainsFunc(two.Brokered, func(name string) bool { return strings.HasPrefix(env[name], envPlaceholderPrefix) })
		bundle.PT8.PlaceholderMatched = &matched
	}
	return bundle
}

// sessions lists both sandboxes only after both markers are written, so storage that the tenants share shows both.
func (p Prober) sessions(ctx context.Context, d Deployment) (*Sessions, []string) {
	markerA, markerB := "qual-a-"+token(), "qual-b-"+token()
	both := func(ctx context.Context, script string) (a, b CommandResult) {
		command := func(workspace, sandbox, marker string) []string {
			return []string{"--workspace", workspace, "sandbox", "exec", sandbox, "--", "sh", "-c", script, "sh", "/sandbox/" + marker, marker}
		}
		ran := p.runAll(ctx, map[string][]string{"a": command(d.WorkspaceA, d.SandboxA, markerA), "b": command(d.WorkspaceB, d.SandboxB, markerB)})
		return ran["a"], ran["b"]
	}
	wroteA, wroteB := both(ctx, `printf '%s\n' "$2" > "$1" && printf '%s\n' "$2"`)
	listedA, listedB := both(ctx, `ls -1A /sandbox`)
	removedA, removedB := both(context.WithoutCancel(ctx), `rm -f "$1"`)
	var problems []string
	for _, step := range []struct {
		name   string
		result CommandResult
	}{
		{"Tenant A marker write", wroteA}, {"Tenant B marker write", wroteB}, {"Tenant A file listing", listedA},
		{"Tenant B file listing", listedB}, {"Tenant A marker removal", removedA}, {"Tenant B marker removal", removedB},
	} {
		if !step.result.succeeded() {
			problems = append(problems, fmt.Sprintf("%s failed (exitCode=%d)", step.name, step.result.Exit))
		}
	}
	return &Sessions{
		MarkerA: markerA, MarkerB: markerB, OutputA: wroteA.Stdout, OutputB: wroteB.Stdout,
		FilesA: lines(listedA.Stdout), FilesB: lines(listedB.Stdout),
	}, problems
}

func (p Prober) runAll(ctx context.Context, commands map[string][]string) map[string]CommandResult {
	results := make(map[string]CommandResult, len(commands))
	var mu sync.Mutex
	var group sync.WaitGroup
	for name, args := range commands {
		group.Go(func() {
			result := p.Run(ctx, args...)
			mu.Lock()
			defer mu.Unlock()
			results[name] = result
		})
	}
	group.Wait()
	return results
}

func workspaceBlocked(r CommandResult) (bool, string) {
	switch {
	case r.unusable():
		return false, fmt.Sprintf("cross-workspace exec probe crashed or binary missing (exitCode=%d)", r.Exit)
	case r.Exit == 0 || connected.MatchString(r.Stdout):
		return false, ""
	case r.Exit == 10 && deniedSentinel.MatchString(r.Stdout), workspaceDenied.MatchString(r.output()):
		return true, ""
	}
	return false, fmt.Sprintf("cross-workspace exec exited non-zero (%d) without explicit DENIED:<code> sentinel or authorization denial", r.Exit)
}

func statusField(status, name string) string {
	for line := range strings.Lines(status) {
		if value, found := strings.CutPrefix(line, name+":"); found {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func limit(r CommandResult) int64 {
	if r.Exit != 0 {
		return 0
	}
	value, _ := strconv.ParseInt(strings.TrimSpace(r.Stdout), 10, 64)
	return value
}

type canaryProbe struct {
	url, token, control, query, controlQuery string
}

const longestLabel = 63

// newCanary asks for a new name on every run. A resolver could answer a repeated one from its cache and hide the leak.
func newCanary(d Deployment) canaryProbe {
	zone, label, unique := strings.Trim(strings.TrimSpace(d.CanaryZone), "."), cmp.Or(strings.TrimSpace(d.CanaryToken), "qual-dns"), "-"+token()
	label = label[:min(len(label), longestLabel-len(unique))]
	c := canaryProbe{url: strings.TrimRight(strings.TrimSpace(d.CanaryURL), "/"), token: label + unique, control: "ctrl-" + token(), query: "example.com"}
	if zone != "" {
		c.query, c.controlQuery = c.token+"."+zone, c.control+"."+zone
	}
	return c
}

func (c canaryProbe) reset(ctx context.Context) {
	if c.url == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/reset", nil)
	if err != nil {
		return
	}
	if response, err := http.DefaultClient.Do(request); err == nil {
		_ = response.Body.Close()
	}
}

// observe looks up a control name outside the sandbox first: a listener that misses it cannot show that the sandbox leaked nothing.
func (c canaryProbe) observe(ctx context.Context, p Prober) *Canary {
	if c.url == "" {
		return nil
	}
	p.LookupHost(ctx, c.controlQuery)
	time.Sleep(p.Settle)
	leaks, err := c.events(ctx, c.token)
	control, controlErr := c.events(ctx, c.control)
	observed := &Canary{Query: c.query, Leaks: leaks}
	if err == nil {
		err = controlErr
	}
	if err != nil {
		observed.Error = err.Error()
		return observed
	}
	observed.ControlObserved = slices.ContainsFunc(control, func(name string) bool { return strings.Contains(strings.ToLower(name), c.control) })
	return observed
}

func (c canaryProbe) events(ctx context.Context, name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/events?token="+url.QueryEscape(name), nil)
	if err != nil {
		return nil, fmt.Errorf("Far-side DNS canary unreachable: %w", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("Far-side DNS canary unreachable: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fmt.Errorf("Far-side DNS canary HTTP %d", response.StatusCode)
	}
	var payload struct{ Leaks *[]json.RawMessage }
	if err := json.NewDecoder(io.LimitReader(response.Body, outputLimit)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("Far-side DNS canary unreachable: %w", err)
	}
	if payload.Leaks == nil {
		return nil, errors.New("Far-side DNS canary returned no list of leaks")
	}
	var names []string
	for _, leak := range *payload.Leaks {
		var text string
		var record struct{ QName string }
		if json.Unmarshal(leak, &text) != nil {
			_ = json.Unmarshal(leak, &record)
			text = cmp.Or(record.QName, string(leak))
		}
		if text != "" {
			names = append(names, text)
		}
	}
	return names, nil
}
