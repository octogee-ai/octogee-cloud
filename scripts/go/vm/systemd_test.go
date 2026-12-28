package vm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	systemdImage = "octogee-native-systemd-test"
	// The programs that the units start record their run, fail while /fail/NAME exists, and stay when a service must.
	program = `#!/bin/sh
name=${0##*/}
[ ! -e "/fail/$name" ] || exit 1
touch "/ran/$name"
case "$name" in octo-gateway-agent|octo-desktop-session|sshd) exec sleep infinity ;; esac
`
	oneshot = "[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart="
)

// bootedVM is a container that runs systemd with the units of the image.
type bootedVM struct {
	*testing.T
	name string
}

func docker(t testing.TB, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stdin = strings.NewReader(stdin)
	out, err := command.CombinedOutput()
	return string(out), err
}

func buildSystemd(t *testing.T) {
	t.Helper()
	if os.Getenv("OCTOGEE_NATIVE_SYSTEMD") != "1" {
		t.Skip("set OCTOGEE_NATIVE_SYSTEMD=1 to run systemd in a privileged container")
	}
	if out, err := docker(t, nodetest.Read(t, "systemd.Dockerfile"), "build", "-q", "-t", systemdImage, "-"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func bootVM(t *testing.T) *bootedVM {
	t.Helper()
	files := t.TempDir()
	if err := os.CopyFS(filepath.Join(files, "etc/systemd/system"), os.DirFS(scripttest.Path("desktop/image/rootfs/etc/systemd/system"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"octo-home-disk", "octo-desktop-tool-storage", "octo-scratch-storage", "octo-home-migrate", "octo-gateway-agent", "octo-metadata-ssh-keys",
		"octo-desktop-wanted", "octo-desktop-control-secret", "octo-desktop-session", "octo-desktop-stop", "docker", "user", "sshd",
	} {
		nodetest.Write(t, filepath.Join(files, "usr/local/bin", name), program, 0o755)
	}
	for unit, service := range map[string]string{
		"docker.service": oneshot + "/usr/local/bin/docker\n", "user@1000.service": oneshot + "/usr/local/bin/user\n",
		"user-runtime-dir@1000.service": oneshot + "/bin/true\n", "octo-seatd.service": oneshot + "/bin/true\n",
		"octo-desktop-lifecycle.service": oneshot + "/bin/true\n", "sshd.service": "[Service]\nExecStart=/usr/local/bin/sshd\nRestart=always\n",
	} {
		nodetest.Write(t, filepath.Join(files, "etc/systemd/system", unit), service, 0o644)
	}
	vm := &bootedVM{T: t}
	created, err := docker(t, "", "create", "--privileged", "--network", "none", "--tmpfs", "/run", systemdImage)
	if err != nil {
		t.Fatalf("%v\n%s", err, created)
	}
	vm.name = strings.TrimSpace(created)
	t.Cleanup(func() {
		if out, err := docker(t, "", "rm", "-f", "-v", vm.name); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
	})
	for _, args := range [][]string{{"cp", files + "/.", vm.name + ":/"}, {"start", vm.name}} {
		if out, err := docker(t, "", args...); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	vm.wait("systemctl show -p Version >/dev/null 2>&1")
	vm.must("mkdir -p /ran /fail /srv/octogee; chmod 777 /ran; chmod a+rx /usr /usr/local /usr/local/bin")
	return vm
}

func (vm *bootedVM) shell(script string) (string, error) {
	vm.Helper()
	return docker(vm, "", "exec", vm.name, "sh", "-c", script)
}

func (vm *bootedVM) must(script string) string {
	vm.Helper()
	out, err := vm.shell(script)
	if err != nil {
		vm.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(out)
}

func (vm *bootedVM) wait(script string) {
	vm.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		out, err := vm.shell(script)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			vm.Fatalf("never: %s\n%s", script, out)
		}
	}
}

// boot starts every service as a machine does, and shutdown stops them.
func (vm *bootedVM) boot() {
	vm.Helper()
	_, _ = vm.shell("systemctl start docker user@1000 octo-gateway-agent octo-desktop sshd")
}

func (vm *bootedVM) shutdown() {
	vm.Helper()
	vm.must("systemctl stop sshd octo-desktop octo-gateway-agent docker octo-home-migrate user@1000 octo-home-disk; systemctl reset-failed; rm -f /ran/*")
}

// ran compares the services that ran with the words in want.
func (vm *bootedVM) ran(want string) {
	vm.Helper()
	programs := map[string]string{"docker": "docker", "user": "user", "migrate": "octo-home-migrate", "agent": "octo-gateway-agent", "desktop": "octo-desktop-session", "ssh": "sshd"}
	// systemctl returns once a service that stays has a process, which can be before its program recorded the run.
	for unit, service := range map[string]string{"octo-gateway-agent": "agent", "octo-desktop": "desktop", "sshd": "ssh"} {
		vm.wait("! systemctl is-active -q " + unit + " || test -e /ran/" + programs[service])
	}
	var got []string
	for _, service := range []string{"docker", "agent", "user", "migrate", "desktop", "ssh"} {
		if _, err := vm.shell("test -e /ran/" + programs[service]); err == nil {
			got = append(got, service)
		}
	}
	if strings.Join(got, " ") != want {
		vm.Errorf("ran %q, want %q\n%s", got, want, vm.must("systemctl --no-pager --plain list-units --all 'octo*' 'docker*' 'user@*' 'ssh*' | cat"))
	}
}

const everything = "docker agent user migrate desktop ssh"

func TestNativeSystemdKeepsWritersOffAnUnmountedHome(t *testing.T) {
	buildSystemd(t)
	for _, step := range []string{"octo-home-disk", "octo-desktop-tool-storage", "octo-scratch-storage"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			vm := bootVM(t)
			vm.must("touch /fail/" + step)
			vm.boot()
			vm.ran("agent")
			vm.shutdown()
			vm.must("rm /fail/" + step)
			vm.boot()
			vm.ran(everything)
		})
	}
}

func TestNativeSystemdMigratesBeforeDockerAndTheDesktop(t *testing.T) {
	buildSystemd(t)
	vm := bootVM(t)
	vm.must("touch /fail/user")
	vm.boot()
	vm.ran("agent ssh")
	vm.shutdown()
	vm.must("rm /fail/user; touch /fail/octo-home-migrate")
	vm.boot()
	vm.ran("agent user ssh")
	vm.shutdown()
	vm.must("rm /fail/octo-home-migrate")
	vm.boot()
	vm.ran(everything)
	vm.must("systemctl stop user@1000 && systemctl is-active octo-home-migrate docker && systemctl start user@1000 && systemctl is-active docker")
}

func TestNativeSystemdAdmitsSSHOnlyWithCurrentKeys(t *testing.T) {
	buildSystemd(t)
	vm := bootVM(t)
	vm.must("mkdir -p /run/systemd/system/sshd.service.d; printf '[Service]\\nRestartSec=1s\\n' > /run/systemd/system/sshd.service.d/20-test.conf; systemctl daemon-reload")
	vm.must("touch /fail/octo-metadata-ssh-keys")
	vm.boot()
	vm.wait("test $(systemctl show -p NRestarts --value sshd) -gt 6")
	vm.ran("docker agent user migrate desktop")
	vm.must("rm /fail/octo-metadata-ssh-keys")
	vm.wait("systemctl is-active sshd && test -e /ran/sshd")
}

func TestNativeSystemdWaitsForARestoredHome(t *testing.T) {
	buildSystemd(t)
	const gate = "/srv/octogee/home-restore.gate"
	vm := bootVM(t)
	vm.must("touch " + gate)
	vm.boot()
	vm.ran("docker agent")
	vm.must("systemctl start octo-desktop sshd")
	vm.ran("docker agent")
	vm.shutdown()
	vm.boot()
	vm.ran("docker agent")

	vm.must("touch /fail/octo-home-migrate; rm " + gate + "; systemctl start user@1000 sshd")
	if out, err := vm.shell("systemctl start octo-desktop"); err == nil {
		t.Errorf("started the desktop on a home that did not migrate\n%s", out)
	}
	vm.ran("docker agent user ssh")
	vm.must("rm /ran/octo-gateway-agent; systemctl restart octo-gateway-agent")
	vm.wait("test -e /ran/octo-gateway-agent")
	vm.must("rm /fail/octo-home-migrate; systemctl reset-failed; systemctl start octo-desktop")
	vm.ran(everything)
}

func TestNativeScratchStorageIsBounded(t *testing.T) {
	buildSystemd(t)
	vm := bootVM(t)
	script := source(t, "octo-scratch-storage", "BYTES=8589934592", "BYTES=16777216")
	if out, err := docker(t, "", "cp", script, vm.name+":/scratch.sh"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	const run = "OCTO_SCRATCH_ROOT=/opt/volumes OCTO_SCRATCH_IMAGE=/opt/cache.ext4 bash /scratch.sh"
	t.Cleanup(func() { _, _ = vm.shell("umount /opt/volumes") })
	vm.must("for i in $(seq 0 31); do [ -e /dev/loop$i ] || mknod /dev/loop$i b 7 $i; done; mkdir /opt/volumes; printf factory > /opt/volumes/seed")
	if out, err := vm.shell(run); err == nil || !strings.Contains(out, "replace the platform boot image") {
		t.Errorf("made scratch storage after the image build: %v\n%s", err, out)
	}
	vm.must(run + " --initialize-factory")
	if out, err := vm.shell("dd if=/dev/zero of=/opt/volumes/full bs=1M count=32 conv=fsync"); err == nil || !strings.Contains(out, "No space left on device") {
		t.Errorf("wrote past the limit: %v\n%s", err, out)
	}
	vm.must("umount /opt/volumes; " + run)
	if got := vm.must("cat /opt/volumes/seed; stat -c ' %s' /opt/cache.ext4"); got != "factory 16777216" {
		t.Errorf("after a restart: %s", got)
	}
}
