package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	computerImage = "octogee-computer-fixture"
	firstMachine  = "11111111222233334444555555555555"
	secondMachine = "aaaaaaaabbbbccccddddeeeeeeeeeeee"
	thirdMachine  = "99999999888877776666555555555555"
)

// migration is a home with migrations of the desktop still to run.
type migration struct {
	root, machine string
	pending       string // what the pending check prints
	check         int    // its exit code when something is pending
	nested        string
	fail          string // the step that fails
	stuck         bool   // migrations stay pending after they ran
	writable      bool   // snapshots are not read-only
}

func newMigration(t *testing.T) *migration {
	m := &migration{root: t.TempDir(), machine: firstMachine, pending: "123-native-home.sh\n"}
	nodetest.Write(t, filepath.Join(m.root, "document.txt"), "keep me", 0o600)
	return m
}

func (m *migration) points() string { return filepath.Join(m.root, ".home-checkpoint/pre-migration") }

func (m *migration) boot(t *testing.T) scripttest.Result {
	t.Helper()
	step := func(name string) reply {
		if name == m.fail {
			return reply{Stderr: name + " failed\n", Exit: 23}
		}
		return reply{}
	}
	return scripttest.Script{
		Path: source(t, "octo-home-migrate"),
		Env: map[string]string{
			"OCTO_VM_STATE_ROOT": m.root, "OCTO_COMPUTER_IMAGE_FILE": nodetest.File(t, "image", computerImage), "OCTO_MACHINE_ID_FILE": nodetest.File(t, "machine-id", m.machine),
		},
		Tools: fakes{
			"sync":   quiet,
			"sysctl": func(call) reply { return step("sysctl") },
			"btrfs": func(c call) reply {
				switch {
				case c.Has("subvolume list"):
					return scripttest.Out(m.nested)
				case c.Has("subvolume snapshot -r"):
					for _, name := range []string{"recovery-image", "recovery-point"} {
						nodetest.Write(t, filepath.Join(c.Args[4], ".home-checkpoint", name), nodetest.Read(t, filepath.Join(c.Args[3], ".home-checkpoint", name)), 0o600)
					}
					return step("snapshot")
				case c.Has("property get") && !m.writable:
					return scripttest.Out("ro=true\n")
				}
				return scripttest.Out("ro=false\n")
			},
			"setpriv": func(c call) reply {
				if !c.Has("--reuid=octo --regid=octo --init-groups") {
					t.Errorf("not as the user of the home: %s", c)
				}
				switch {
				case c.Has("rm"):
					return step("offer")
				case !c.Has("HOME=/home/octo USER=octo", "XDG_RUNTIME_DIR=/run/user/1000 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus"):
					t.Errorf("no user session: %s", c)
				case c.Has("--pending") && m.pending == "" && m.check == 0:
					return reply{Exit: 1}
				case c.Has("--pending"):
					return reply{Stdout: m.pending, Exit: m.check}
				case m.fail != "migrate" && !m.stuck:
					m.pending = ""
				}
				return step("migrate")
			},
		},
	}.Run(t)
}

func TestHomeMigratesAfterItsRecoveryPoint(t *testing.T) {
	t.Parallel()
	m := newMigration(t)
	m.boot(t).Succeeded(t).Ordered(t, "btrfs subvolume snapshot -r "+m.root+" "+m.points()+"/"+computerImage+"-"+firstMachine, "btrfs property get", "omarchy migrate --pending",
		"omarchy migrate", "rm -f /home/octo/.local/state/omarchy/next-boot/omarchy-default-browser-offer-chrome", "sysctl -q -p /etc/sysctl.d/zzz-octogee-computer.conf", "omarchy migrate --pending")

	again := m.boot(t).Succeeded(t)
	again.Never(t, "snapshot")
	again.Never(t, "sysctl")
	if ran := again.Matching("omarchy migrate"); len(ran) != 1 {
		t.Errorf("a migrated home ran %v", ran)
	}
}

func TestHomeStaysClosedUntilItsMigrationsComplete(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change  func(*migration)
		refusal string
		started bool // whether anything ran on the home
	}{
		"nested subvolume":       {func(m *migration) { m.nested = "ID 256 gen 3 top level 5 path user-subvolume\n" }, "nested user subvolumes", false},
		"no snapshot":            {func(m *migration) { m.fail = "snapshot" }, "snapshot failed", false},
		"writable snapshot":      {func(m *migration) { m.writable = true }, "is not read-only", false},
		"migration fails":        {func(m *migration) { m.fail = "migrate" }, "migrate failed", true},
		"migration stays":        {func(m *migration) { m.stuck = true }, "remain pending", true},
		"check fails":            {func(m *migration) { m.check = 2 }, "native pending check failed (2)", true},
		"check is ambiguous":     {func(m *migration) { m.pending = "\n" }, "native pending check failed (0)", true},
		"kernel settings remain": {func(m *migration) { m.fail = "sysctl" }, "sysctl failed", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMigration(t)
			tc.change(m)
			result := m.boot(t).Refused(t, tc.refusal)
			if started := len(result.Matching("setpriv")) > 0; started != tc.started {
				t.Errorf("ran on the home: %t", started)
			}
		})
	}
}

func TestRecoveryPointsAreNeverReplaced(t *testing.T) {
	t.Parallel()
	m := newMigration(t)
	m.stuck = true
	m.boot(t).Refused(t, "remain pending")
	before := filepath.Join(m.points(), computerImage+"-"+firstMachine, "before-migration")
	nodetest.Write(t, before, "good", 0o600)
	m.stuck = false
	m.boot(t).Succeeded(t).Never(t, "snapshot")

	m.machine = secondMachine
	second := m.boot(t).Succeeded(t)
	if len(second.Matching("snapshot -r", secondMachine)) != 1 {
		t.Errorf("no recovery point for a replacement machine: %v", second.Calls)
	}
	m.machine = thirdMachine
	third := m.boot(t).Refused(t, "recovery retention is full")
	third.Never(t, "btrfs")
	third.Never(t, "setpriv")
	if entries, err := os.ReadDir(m.points()); err != nil || len(entries) != 2 || nodetest.Read(t, before) != "good" {
		t.Errorf("kept %v, %v", entries, err)
	}
	m.machine = strings.Repeat("x", 32)
	m.boot(t).Refused(t, "invalid native machine identity")
}
