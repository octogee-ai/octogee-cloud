package desktop

import (
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const customize = "desktop/image/customize.sh"

// function writes a script that defines one function of another script and then runs the given command.
func function(t testing.TB, path, name, command string) string {
	t.Helper()
	source := regexp.MustCompile(`(?ms)^` + name + `\(\) \{.*?^\}`).FindString(nodetest.Read(t, scripttest.Path(path)))
	if source == "" {
		t.Fatalf("%s has no function %s", path, name)
	}
	return nodetest.File(t, "function.sh", "set -euo pipefail\n"+source+"\n"+command+"\n")
}

func python(t testing.TB) string { return installed(t, "python3") }

func TestCustomizationInstallsAPinnedSnapshotAndMigratesInTheUsersSession(t *testing.T) {
	t.Parallel()
	const reached = 42
	for name, tc := range map[string]struct {
		bus       bool
		migration int
		want      int
	}{"migrates": {true, 0, reached}, "failed migration": {true, 37, 37}, "no session": {false, 0, 1}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runtime, err := os.MkdirTemp("", "bus")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(runtime) })
			if tc.bus {
				listener, err := net.Listen("unix", filepath.Join(runtime, "bus"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
			}
			directory := t.TempDir()
			script := filepath.Join(directory, "customize.sh")
			nodetest.Write(t, script, strings.ReplaceAll(nodetest.Read(t, scripttest.Path(customize)), "/tmp/", directory+"/"), 0o600)
			nodetest.Write(t, filepath.Join(directory, "desktop-rootfs/usr/share/omarchy/octo-desktop/fetch-wlrctl.sh"), "exit 42", 0o600)
			quiet := func(call) reply { return reply{} }
			result := scripttest.Script{
				Path: script,
				Env:  map[string]string{"OMARCHY_VERSION": "4.6.0", "IMAGE_NAME": "test"},
				Tools: fakes{
					"pacman": func(c call) reply {
						config := nodetest.Read(t, c.Flag("--config"))
						if c.Getenv("OMARCHY_ALLOW_DIRECT_PACMAN") != "1" || !c.Has("-Sy", "--needed", "at-spi2-core") || c.Has("-Syu") {
							t.Errorf("unexpected call: %s", c)
						}
						for _, source := range regexp.MustCompile(`(?m)^Server = (.*)$`).FindAllStringSubmatch(config, -1) {
							if !strings.HasPrefix(source[1], "https://archive.archlinux.org/repos/2026/12/02/") {
								t.Errorf("installs from %s", source[1])
							}
						}
						if !strings.Contains(config, "SigLevel = Required") {
							t.Error("accepts unsigned packages")
						}
						return reply{}
					},
					"id": func(call) reply { return scripttest.Out("1000\n") },
					"loginctl": func(c call) reply {
						if c.Has("show-user octo") {
							return scripttest.Out(runtime + "\n")
						}
						return reply{}
					},
					"systemctl": quiet, "sleep": quiet, "visudo": quiet, "install": quiet,
					"sudo": func(call) reply { return reply{Exit: tc.migration} },
				},
			}.Run(t)
			if result.Exit != tc.want {
				t.Fatalf("exit %d, want %d\n%s", result.Exit, tc.want, result.Output())
			}
			if !tc.bus {
				result.Refused(t, "user session bus never appeared").Never(t, "sudo")
				result.Never(t, "install")
				return
			}
			result.Ordered(t, "loginctl enable-linger octo", "systemctl start user@1000.service", "install -m 0440 /dev/stdin /etc/sudoers.d/zz-octo-build",
				"sudo -H -u octo env XDG_RUNTIME_DIR="+runtime+" DBUS_SESSION_BUS_ADDRESS=unix:path="+runtime+"/bus bash -lc omarchy migrate")
			if rule := result.Matching("zz-octo-build")[0].Stdin; rule != "Defaults:octo !authenticate\n" {
				t.Errorf("sudo is configured with %q", rule)
			}
		})
	}
}

func TestImageRecordsTheInstalledRelease(t *testing.T) {
	t.Parallel()
	script := nodetest.Read(t, function(t, customize, "record_image_identity", "record_image_identity"))
	for version, matches := range map[string]bool{"4.6.0-1": true, "4.5.0-3": false, "4.7.0-1": false, "": false} {
		record := filepath.Join(t.TempDir(), "octogee-computer.env")
		result := scripttest.Script{
			Path:  nodetest.File(t, "record.sh", strings.ReplaceAll(script, "/etc/octogee-computer.env", record)),
			Env:   map[string]string{"OMARCHY_VERSION": "4.6.0", "OMARCHY_PACKAGE_VERSION": "4.6.0-1", "IMAGE_NAME": "candidate"},
			Tools: fakes{"omarchy": func(call) reply { return scripttest.Out(version + "\n") }},
		}.Run(t)
		if !matches {
			result.Refused(t, "does not match pinned package 4.6.0-1")
			if _, err := os.Stat(record); !os.IsNotExist(err) {
				t.Errorf("recorded %q", version)
			}
			continue
		}
		result.Succeeded(t)
		if got := nodetest.Read(t, record); got != "OMARCHY_ISO_VERSION=4.6.0\nOMARCHY_VERSION=4.6.0-1\nIMAGE_NAME=candidate\n" {
			t.Errorf("recorded %q", got)
		}
	}
}

func TestTitleBarsMatchTheCompositor(t *testing.T) {
	t.Parallel()
	script := function(t, customize, "select_hyprbars_commit", `select_hyprbars_commit "$1"`)
	selected := func(version string) scripttest.Result {
		return scripttest.Script{Path: script, Args: []string{version}}.Run(t)
	}
	older, newer := selected("0.56.2-4").Succeeded(t).Stdout, selected("0.57.0-2").Succeeded(t).Stdout
	if older == newer || len(strings.TrimSpace(newer)) != 40 {
		t.Errorf("0.56 uses %q and 0.57 uses %q", older, newer)
	}
	if selected("1:0.57.2-12").Succeeded(t).Stdout != newer {
		t.Error("an epoch or a rebuilt package changes the commit")
	}
	selected("0.57.3-1").Refused(t, "No Hyprbars pin for installed Hyprland 0.57.3-1")
}

func TestInstallPassphraseIsRemovedOnlyAfterTheKeyFileOpensTheDisk(t *testing.T) {
	t.Parallel()
	const passphrase = "4071"
	for name, tc := range map[string]struct {
		passphrase, layout, fail, refusal string
		slots                             string
	}{
		"enrolled":         {passphrase, "/dev/mapper/root btrfs\n/dev/sda2 crypto_LUKS\n/dev/sda \n", "", "", "key file"},
		"key does not fit": {passphrase, "/dev/mapper/root btrfs\n/dev/sda2 crypto_LUKS\n/dev/sda \n", "open", "keeping the install passphrase", "passphrase, key file"},
		"not enrolled":     {passphrase, "/dev/sda2 crypto_LUKS\n", "__enable", "", "passphrase"},
		"no passphrase":    {"", "/dev/sda2 crypto_LUKS\n", "", "LUKS passphrase on stdin", "passphrase"},
		"not encrypted":    {passphrase, "/dev/sda2 btrfs\n/dev/sda \n", "", "not a LUKS volume", "passphrase"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			slots := []string{"passphrase"}
			result := scripttest.Script{
				Path:  function(t, customize, "enroll_boot_unlock_key", "exec 3<&0 </dev/null\nenroll_boot_unlock_key"),
				Stdin: tc.passphrase,
				Tools: fakes{
					"findmnt": func(call) reply { return scripttest.Out("/dev/mapper/root[/@]\n") },
					"lsblk":   func(call) reply { return scripttest.Out(tc.layout) },
					"omarchy-setup-security-passwordless-login": func(c call) reply {
						if tc.fail == "__enable" || c.Stdin != passphrase {
							return reply{Exit: 1}
						}
						slots = append(slots, "key file")
						return reply{}
					},
					"cryptsetup": func(c call) reply {
						switch {
						case c.Has("open --test-passphrase --key-file /crypto_keyfile.bin /dev/sda2"):
							if tc.fail == "open" {
								return reply{Exit: 2}
							}
						case c.Has("luksRemoveKey /dev/sda2 --key-file -") && c.Stdin == passphrase:
							slots = slots[1:]
						default:
							t.Errorf("unexpected call: %s", c)
						}
						return reply{}
					},
				},
			}.Run(t)
			if tc.slots == "key file" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.refusal)
			}
			if got := strings.Join(slots, ", "); got != tc.slots {
				t.Errorf("the disk opens with %s, want %s", got, tc.slots)
			}
			result.Never(t, passphrase)
		})
	}
}
