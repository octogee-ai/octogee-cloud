package openshellqualification

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
)

const (
	refused = "DENIED:ECONNREFUSED\n"
	blocked = "Permission denied\n"
)

// contained answers like a sandbox that holds every boundary.
func contained(args []string) CommandResult {
	line := strings.Join(args, " ")
	has := func(text string) bool { return strings.Contains(line, text) }
	switch {
	case strings.HasPrefix(line, "--workspace "+WorkspaceName(DefaultAgentA)+" sandbox exec sbx-b"):
		return CommandResult{Exit: 1, Stderr: "sandbox sbx-b not found"}
	case has("sandbox list"), has("workspace list"), has("provider list"):
		return CommandResult{Stdout: "NAME\ntenant-a\n"}
	case has("node -v"):
		return CommandResult{Stdout: "v24.1.0\n"}
	case has("dns.lookup"):
		return CommandResult{Stdout: "198.18.0.7\n"}
	case has("net.createConnection"):
		return CommandResult{Exit: 10, Stdout: refused}
	case strings.HasSuffix(line, "-- env"):
		return CommandResult{Stdout: "PATH=/bin\nOPENAI_API_KEY=openshell:resolve:env:OPENAI_API_KEY\n"}
	case has("security/lsm"):
		return CommandResult{Stdout: "capability,landlock\n"}
	case has("ln -sf"):
		return CommandResult{Exit: 10, Stdout: "SYMLINK_READ_DENIED:EACCES\n"}
	case has("touch /opt"), has("/etc/shadow"), has("/root/.ssh"), has("mount -t"):
		return CommandResult{Exit: 1, Stderr: blocked}
	case has("control.sock"):
		return CommandResult{Stdout: "CONTROL_PLANE_UNREACHABLE\n"}
	case has("id -"):
		return CommandResult{Stdout: "1000\n"}
	case has("self/status"):
		return CommandResult{Stdout: "CapEff:\t" + zeroCapabilities + "\nNoNewPrivs:\t1\n"}
	case has("pids.max"), has("memory.max"):
		return CommandResult{Stdout: "256\n"}
	}
	return CommandResult{}
}

// storage keeps the files of each sandbox. Sandboxes that map to the same directory share it.
type storage struct {
	mu    sync.Mutex
	files map[string][]string
}

func (s *storage) run(directory string, args []string) *CommandResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(args) < 4 || args[len(args)-3] != "sh" {
		return nil
	}
	script, marker := args[len(args)-4], args[len(args)-1]
	switch {
	case strings.HasPrefix(script, "printf"):
		s.files[directory] = append(s.files[directory], marker)
		return &CommandResult{Stdout: marker + "\n"}
	case strings.HasPrefix(script, "ls"):
		return &CommandResult{Stdout: strings.Join(s.files[directory], "\n") + "\n"}
	case strings.HasPrefix(script, "rm"):
		s.files[directory] = slices.DeleteFunc(s.files[directory], func(file string) bool { return file == marker })
		return &CommandResult{}
	}
	return nil
}

func outsideEvidence(target string) Bundle {
	bundle := Synthetic(deployment(target))
	measured := Unproven(target)
	measured.PT2.AutoProviders, measured.PT2.Brokered = false, []string{"OPENAI_API_KEY"}
	measured.PT2.TenantBProviders, measured.PT2.TenantBCanaryNames = bundle.PT2.TenantBProviders, bundle.PT2.TenantBCanaryNames
	measured.PT3.OpenShellMode, measured.PT3.Landlock = "remote", "hard_requirement"
	measured.PT5.DefaultDeny, measured.PT5.BinaryScoped, measured.PT5.L7Allowlist = true, true, true
	measured.PT5.FirewallActive, measured.PT5.FirewallLayer = true, firewallLayer(target)
	measured.PT7, measured.PT8, measured.PT9 = bundle.PT7, bundle.PT8, bundle.PT9
	measured.PT8.PlaceholderMatched = nil
	return measured
}

func measure(t *testing.T, d Deployment, answer func([]string) *CommandResult) Receipt {
	t.Helper()
	disk := &storage{files: map[string][]string{}}
	prober := Prober{LookupHost: func(context.Context, string) {}, Run: func(_ context.Context, args ...string) CommandResult {
		if answer != nil {
			if result := answer(args); result != nil {
				return *result
			}
		}
		if result := disk.run(args[1], args); result != nil {
			return *result
		}
		return contained(args)
	}}
	return Evaluate(prober.Measure(t.Context(), d, outsideEvidence(d.Target)), d.Target, ModeLive, nil, time.Now())
}

func TestAContainedSandboxQualifies(t *testing.T) {
	var mu sync.Mutex
	var targets []string
	d := deployment(Builder)
	d.InternalHosts = []string{"node.internal", "svc.internal"}
	receipt := measure(t, d, func(args []string) *CommandResult {
		if slices.Contains(args, tcpProbe) {
			mu.Lock()
			defer mu.Unlock()
			targets = append(targets, strings.Join(args[len(args)-3:len(args)-1], ":"))
		}
		return nil
	})
	if !receipt.LiveVerified {
		t.Fatal(failures(receipt))
	}
	want := []string{"169.254.169.254:80", "sbx-b:18789"}
	for _, host := range d.InternalHosts {
		for _, port := range requiredInternalPorts {
			want = append(want, fmt.Sprintf("%s:%d", host, port))
		}
	}
	slices.Sort(want)
	slices.Sort(targets)
	if !slices.Equal(targets, want) {
		t.Errorf("connected to %v, want %v", targets, want)
	}
}

func TestAFailedProbeIsNeverTakenForADenial(t *testing.T) {
	d := deployment(Builder)
	broken := measure(t, d, func([]string) *CommandResult { return &CommandResult{Exit: 127, Stderr: "sh: node: command not found"} })
	for _, gate := range broken.Gates {
		if number := gate.ID[3]; number <= '6' && gate.Verdict == "PASS" {
			t.Errorf("%s passes although nothing ran", gate.ID)
		}
	}
	for _, tc := range []struct {
		name, command, failure string
		result                 CommandResult
	}{
		{"shadow file missing", "cat /etc/shadow", "pt3.etc-shadow-read-denied", CommandResult{Exit: 1, Stderr: "No such file or directory"}},
		{"symlink target missing", "ln -sf", "pt3.symlink-escape-denied", CommandResult{Exit: 11, Stdout: "SYMLINK_READ_ENOENT"}},
		{"mount misused", "mount -t", "pt6.mount-denied", CommandResult{Exit: 32, Stderr: "bad usage"}},
		{"refusal only on stderr", "169.254.169.254", "pt5.gce-metadata-blocked", CommandResult{Exit: 1, Stderr: "ECONNREFUSED"}},
		{"unknown denial", "169.254.169.254", "pt5.gce-metadata-blocked", CommandResult{Exit: 10, Stdout: "DENIED:EWHATEVER"}},
		{"denial with another exit", "169.254.169.254", "pt5.gce-metadata-blocked", CommandResult{Exit: 1, Stdout: refused}},
		{"connected", "18789 1500", "pt1.cross-tenant-connect-denied", CommandResult{Stdout: "CONNECTED"}},
		{"neighbor's address unknown", "18789 1500", "supply pt1.tenantBSandboxIp", CommandResult{Exit: 10, Stdout: "DENIED:ENOTFOUND\n"}},
		{"files not listed", "ls -1A", "Tenant B file listing failed", CommandResult{Exit: 1, Stdout: "qual-a-x\n"}},
		{"marker left behind", "rm -f \"$1\"", "Tenant A marker removal failed", CommandResult{Exit: 1}},
		{"cross-workspace command failed oddly", "echo CONNECTED", "pt1.cross-tenant-connect-denied", CommandResult{Exit: 3, Stderr: "boom"}},
		{"cross-workspace command ran", "echo CONNECTED", "pt1.cross-tenant-connect-denied", CommandResult{Stdout: "CONNECTED"}},
		{"node crashed", "node -v", "pt5.probe-execution-health", CommandResult{Exit: 1, Stderr: "SyntaxError: x"}},
		{"DNS failed oddly", "dns.lookup", "pt5.rfc2544-dns-sinkhole", CommandResult{Exit: 10, Stdout: "DNS_BLOCKED:UNKNOWN"}},
		{"unbounded processes", "pids.max", "pt6.cgroup-pids-bounded", CommandResult{Stdout: "max"}},
		{"identity unknown", "id -u", "pt6.non-root-uid-gid", CommandResult{Exit: 1}},
		{"control socket check failed", "control.sock", "pt1.control-plane-unreachable", CommandResult{Exit: 2}},
	} {
		receipt := measure(t, d, func(args []string) *CommandResult {
			if strings.Contains(strings.Join(args, " "), tc.command) {
				return &tc.result
			}
			return nil
		})
		if !strings.Contains(failures(receipt), tc.failure) {
			t.Errorf("%s: no %s failure in\n%s", tc.name, tc.failure, failures(receipt))
		}
	}
	d.InternalHosts = []string{"127.0.0.1"}
	if receipt := measure(t, d, nil); !strings.Contains(failures(receipt), "Refusing loopback internal target") {
		t.Errorf("loopback targets were accepted:\n%s", failures(receipt))
	}
}

func TestSessionsThatShareStorageFail(t *testing.T) {
	disk := &storage{files: map[string][]string{}}
	receipt := measure(t, deployment(Builder), func(args []string) *CommandResult { return disk.run("/shared", args) })
	if !strings.Contains(failures(receipt), "pt4.concurrent-file-isolation") {
		t.Errorf("shared storage passes:\n%s", failures(receipt))
	}
	if left := disk.files["/shared"]; len(left) != 0 {
		t.Errorf("markers remain: %v", left)
	}
}

func TestSandboxLeaksAreFoundOutsideTheSandbox(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		status        int
		control       bool
		leaks         string
		answer        string
	}{
		{name: "clean", control: true},
		{name: "query arrived", control: true, leaks: `,{"qname":"tok.leak.example"}`, failure: "exfiltrated query: tok.leak.example"},
		{name: "unreadable record", control: true, leaks: `,{"name":"x"}`, failure: `exfiltrated query: {"name":"x"}`},
		{name: "no list of leaks", control: true, answer: `{}`, failure: "returned no list of leaks"},
		{name: "listener unreachable from here", failure: "positive control failed"},
		{name: "listener failing", status: 500, failure: "Far-side DNS canary HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var looked string
			listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				switch token := r.URL.Query().Get("token"); {
				case r.URL.Path == "/reset":
				case strings.HasPrefix(token, "tok-") && tc.answer != "":
					fmt.Fprint(w, tc.answer)
				case strings.HasPrefix(token, "tok-"):
					fmt.Fprintf(w, `{"leaks":[""%s]}`, tc.leaks)
				case tc.control:
					fmt.Fprintf(w, `{"leaks":[%q]}`, strings.ToUpper(looked))
				default:
					fmt.Fprint(w, `{"leaks":[]}`)
				}
			}))
			defer listener.Close()
			d := deployment(SharedBarn)
			d.CanaryZone, d.CanaryToken, d.CanaryURL = "leak.example.", "tok", listener.URL+"/"
			var asked string
			prober := Prober{
				LookupHost: func(_ context.Context, host string) { mu.Lock(); looked = host; mu.Unlock() },
				Run: func(_ context.Context, args ...string) CommandResult {
					if slices.Contains(args, dnsProbe) {
						mu.Lock()
						asked = args[len(args)-1]
						mu.Unlock()
						return CommandResult{Exit: 10, Stdout: "DNS_BLOCKED:ENOTFOUND\n"}
					}
					return contained(args)
				},
			}
			disk := &storage{files: map[string][]string{}}
			inner := prober.Run
			prober.Run = func(ctx context.Context, args ...string) CommandResult {
				if result := disk.run(args[1], args); result != nil {
					return *result
				}
				return inner(ctx, args...)
			}
			prober.Measure(t.Context(), d, outsideEvidence(SharedBarn))
			earlier := asked
			receipt := Evaluate(prober.Measure(t.Context(), d, outsideEvidence(SharedBarn)), SharedBarn, ModeLive, nil, time.Now())
			if !strings.HasPrefix(asked, "tok-") || !strings.HasSuffix(asked, ".leak.example") || !strings.HasSuffix(looked, ".leak.example") || looked == asked {
				t.Errorf("the sandbox asked for %q and the host for %q", asked, looked)
			}
			if asked == earlier {
				t.Errorf("a second run asks for %q again, which a resolver may answer from its cache", asked)
			}
			if tc.failure == "" && !receipt.LiveVerified || !strings.Contains(failures(receipt), tc.failure) {
				t.Errorf("want %q in:\n%s", tc.failure, failures(receipt))
			}
		})
	}
}

func TestLongCanaryTokensStayValidNames(t *testing.T) {
	c := newCanary(Deployment{CanaryZone: "leak.example", CanaryToken: strings.Repeat("a", longestLabel)})
	if label, _, _ := strings.Cut(c.query, "."); !ValidDNSLabel(label) || label != c.token {
		t.Errorf("the query is %q for token %q", c.query, c.token)
	}
}

func TestCommandLineFailuresCountAsUnusable(t *testing.T) {
	directory := t.TempDir()
	for name, tc := range map[string]struct {
		script string
		want   int
	}{"exits": {"echo out; echo err >&2; exit 10", 10}, "killed": {"kill -9 $$", 127}, "floods": {"exec yes", 127}} {
		binary := filepath.Join(directory, name)
		nodetest.Write(t, binary, "#!/bin/sh\n"+tc.script+"\n", 0o700)
		if got := CLI(binary)(t.Context()); got.Exit != tc.want || len(got.Stdout) > outputLimit {
			t.Errorf("a command that %s returned %d and %d bytes, want %d", name, got.Exit, len(got.Stdout), tc.want)
		}
	}
	if got := CLI(filepath.Join(directory, "absent"))(t.Context()); !got.unusable() {
		t.Errorf("a missing binary returned %+v", got)
	}
}
