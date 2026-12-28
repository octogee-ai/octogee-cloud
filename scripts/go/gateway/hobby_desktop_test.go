package gateway

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// The message bus runs the session as its child. BAD_PID makes it publish another process ID than that of the session.
const messageBus = `#!/bin/bash
trap 'echo "bus stopped" >> "$EVENTS"' TERM
trap '' INT
echo bus >> "$EVENTS"
while [ -n "$HOLD" ] && [ ! -e "$EVENTS.hold" ]; do sleep 0.01; done
shift
if [ -n "$BAD_PID" ]; then
  "$SESSION" & child=$!
  case "$BAD_PID" in self) BAD_PID=$PPID ;; bus) BAD_PID=$$ ;; esac
  echo "$BAD_PID" > "${@: -1}.tmp"
  /bin/mv "${@: -1}.tmp" "${@: -1}"
else
  "$@" & child=$!
fi
echo "$child" > "$EVENTS.child"
while :; do
  wait "$child"; status=$?
  kill -0 "$child" 2>/dev/null || break
done
echo joined >> "$EVENTS"
exit "$status"
`

const desktopSession = `#!/bin/bash
stopping=0
trap 'echo stopping >> "$EVENTS"; stopping=1' TERM
echo ready >> "$EVENTS"
while [ "$stopping" = 0 ] || [ ! -e "$RELEASE" ]; do sleep 0.01; done
echo stopped >> "$EVENTS"
exit "$STATUS"
`

type hobbyDesktop struct {
	*testing.T
	dir     string
	command *exec.Cmd
	stderr  bytes.Buffer
	done    chan struct{}
}

func startHobbyDesktop(t *testing.T, env ...string) *hobbyDesktop {
	t.Helper()
	d := &hobbyDesktop{T: t, dir: t.TempDir(), done: make(chan struct{})}
	nodetest.Write(t, d.path("bin/dbus-run-session"), messageBus, 0o700)
	nodetest.Write(t, d.path("session"), desktopSession, 0o700)
	source := strings.NewReplacer("HOME=/home/octo", "HOME="+d.dir, "/run/user/1000", d.path("runtime"), "/usr/local/bin/octogee-hobby-session", d.path("session")).
		Replace(nodetest.Read(t, scripttest.Path("gateway/hobby-desktop.sh")))
	nodetest.Write(t, d.path("desktop.sh"), source, 0o600)
	d.command = exec.Command("bash", d.path("desktop.sh"))
	d.command.Env = append([]string{"PATH=" + d.path("bin") + ":" + os.Getenv("PATH"), "EVENTS=" + d.path("events"), "RELEASE=" + d.path("release"), "SESSION=" + d.path("session"), "STATUS=0"}, env...)
	d.command.Stderr = &d.stderr
	d.command.WaitDelay = time.Second
	d.command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := d.command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-d.command.Process.Pid, syscall.SIGKILL)
		<-d.done
	})
	go func() {
		_ = d.command.Wait()
		close(d.done)
	}()
	return d
}

func (d *hobbyDesktop) path(name string) string { return filepath.Join(d.dir, name) }

func (d *hobbyDesktop) events() []string {
	content, err := os.ReadFile(d.path("events"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		d.Error(err)
	}
	return strings.Split(strings.TrimSpace(string(content)), "\n")
}

func (d *hobbyDesktop) await(event string) {
	d.Helper()
	for deadline := time.Now().Add(20 * time.Second); !slices.Contains(d.events(), event); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			d.Fatalf("no %q after %q", event, d.events())
		}
	}
}

func (d *hobbyDesktop) signal(signals ...syscall.Signal) {
	d.Helper()
	for _, signal := range signals {
		if err := d.command.Process.Signal(signal); err != nil {
			d.Fatal(err)
		}
	}
}

func (d *hobbyDesktop) running() bool {
	select {
	case <-d.done:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

func (d *hobbyDesktop) release() { nodetest.Write(d, d.path("release"), "", 0o600) }

func (d *hobbyDesktop) exit() int {
	d.Helper()
	select {
	case <-d.done:
	case <-time.After(20 * time.Second):
		d.Fatalf("still running after %q", d.events())
	}
	if left, err := filepath.Glob(d.path("runtime/octogee-hobby-session.*")); err != nil || len(left) != 0 {
		d.Errorf("left %v, %v", left, err)
	}
	return d.command.ProcessState.ExitCode()
}

func TestHobbyDesktopWaitsForItsSessionToStop(t *testing.T) {
	t.Parallel()
	for _, status := range []int{0, 23} {
		d := startHobbyDesktop(t, "STATUS="+strconv.Itoa(status))
		d.await("ready")
		d.signal(syscall.SIGTERM)
		d.await("stopping")
		d.signal(syscall.SIGINT, syscall.SIGTERM)
		if !d.running() {
			t.Fatal("left before its session stopped")
		}
		d.release()
		if exit := d.exit(); exit != status {
			t.Errorf("exit %d, want that of the session, %d", exit, status)
		}
		if want := []string{"bus", "ready", "stopping", "stopped", "joined"}; !slices.Equal(d.events(), want) {
			t.Errorf("events %q, want %q", d.events(), want)
		}
	}
}

func TestHobbyDesktopStopsASessionThatIsStillStarting(t *testing.T) {
	t.Parallel()
	d := startHobbyDesktop(t, "HOLD=1")
	d.await("bus")
	d.signal(syscall.SIGTERM, syscall.SIGINT)
	if !d.running() {
		t.Fatal("left a session that is starting")
	}
	d.release()
	nodetest.Write(t, d.path("events.hold"), "", 0o600)
	if exit := d.exit(); exit != 0 && exit != 143 {
		t.Errorf("exit %d", exit)
	}
	if slices.Contains(d.events(), "bus stopped") || !slices.Contains(d.events(), "joined") {
		t.Errorf("events %q", d.events())
	}
}

func TestHobbyDesktopSignalsOnlyItsOwnSession(t *testing.T) {
	t.Parallel()
	for _, pid := range []string{"0", "1", "self", "bus", "another"} {
		t.Run(pid, func(t *testing.T) {
			t.Parallel()
			other := exec.Command("sleep", "60")
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = other.Process.Kill(), other.Wait() })
			published := pid
			if pid == "another" {
				published = strconv.Itoa(other.Process.Pid)
			}
			d := startHobbyDesktop(t, "BAD_PID="+published)
			d.await("ready")
			d.signal(syscall.SIGTERM)
			if !d.running() || slices.Contains(d.events(), "stopping") || slices.Contains(d.events(), "bus stopped") {
				t.Errorf("events %q", d.events())
			}
			if err := other.Process.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("stopped another process: %v", err)
			}
			d.release()
			child, err := strconv.Atoi(strings.TrimSpace(nodetest.Read(t, d.path("events.child"))))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(child, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if exit := d.exit(); exit != 1 || !strings.Contains(d.stderr.String(), "hobby-desktop: ") {
				t.Errorf("exit %d without a reason: %s", exit, d.stderr.String())
			}
		})
	}
}

func TestHobbyDesktopNeedsToKnowItsSession(t *testing.T) {
	t.Parallel()
	d := startHobbyDesktop(t, "HOLD=1")
	d.await("bus")
	nodetest.Write(t, d.path("bin/mv"), "#!/bin/bash\nexit 23\n", 0o700)
	nodetest.Write(t, d.path("events.hold"), "", 0o600)
	if exit := d.exit(); exit != 23 || slices.Contains(d.events(), "ready") {
		t.Errorf("exit %d after %q", exit, d.events())
	}
}

// The processes of a session run until they are told to stop. The gateway waits for the others and then exits by itself.
const sessionProcess = `#!/bin/bash
name=${0##*/}
trap 'echo "stop $name" >> "$EVENTS"; exit 0' TERM
echo "start $name" >> "$EVENTS"
while [ "$name" != entrypoint.sh ] || [ "$(grep -c start "$EVENTS")" -lt 7 ]; do sleep 0.01; done
exit "$GATEWAY_EXIT"
`

func TestHobbySessionEndsWithItsGateway(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("bash", "-c", "help wait").Output(); err != nil || !bytes.Contains(out, []byte("-p")) {
		t.Skip("needs the Bash 5 of the gateway image")
	}
	others := []string{"Xvnc", "octo-desktop-browser", "octo-desktop-control", "octogee-desktop-node", "openbox", "tint2"}
	for gateway, want := range map[string]int{"72": 0, "2": 1, "0": 1} {
		dir := t.TempDir()
		for _, name := range append([]string{"entrypoint.sh"}, others...) {
			nodetest.Write(t, filepath.Join(dir, "bin", name), sessionProcess, 0o700)
		}
		nodetest.Write(t, filepath.Join(dir, "octogee-openclaw-vnc/.keep"), "", 0o600)
		source := strings.ReplaceAll(nodetest.Read(t, scripttest.Path("gateway/hobby-session.sh")), "/usr/local/bin/", filepath.Join(dir, "bin")+"/")
		quiet := func(scripttest.Call) scripttest.Reply { return scripttest.Reply{} }
		result := scripttest.Script{
			Path: nodetest.File(t, "session.sh", source),
			Env: map[string]string{
				"PATH": filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "XDG_RUNTIME_DIR": dir, "EVENTS": filepath.Join(dir, "events"),
				"GATEWAY_EXIT": gateway, "OPENCLAW_GATEWAY_TOKEN": "fixture", "OCTO_DESK_WATCH_INTERVAL": "0.05",
			},
			Tools: map[string]func(scripttest.Call) scripttest.Reply{
				"tigervncpasswd": quiet, "xdpyinfo": quiet, "xsetroot": quiet,
				"wmctrl": func(scripttest.Call) scripttest.Reply { return scripttest.Out("0x1 0 127.0.0.1__desk.Chromium\n") },
			},
		}.Run(t)
		if result.Exit != want {
			t.Errorf("the gateway exits %s: exit %d, want %d\n%s", gateway, result.Exit, want, result.Output())
		}
		for _, name := range others {
			if !strings.Contains(nodetest.Read(t, filepath.Join(dir, "events")), "stop "+name+"\n") {
				t.Errorf("the gateway exits %s: %s was not stopped", gateway, name)
			}
		}
	}
}
