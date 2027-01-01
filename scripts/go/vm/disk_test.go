// Package vm tests the scripts that boot a computer's VM: its disks, its home and its gateway agent.
package vm

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type (
	call  = scripttest.Call
	reply = scripttest.Reply
	fakes = map[string]func(call) reply
)

const programs = "desktop/image/rootfs/usr/local/bin/"

// source copies a program to a .sh file, which scripttest runs with bash, after the given replacements.
func source(t testing.TB, name string, replacements ...string) string {
	t.Helper()
	return nodetest.File(t, name+".sh", strings.NewReplacer(replacements...).Replace(nodetest.Read(t, scripttest.Path(programs+name))))
}

func quiet(call) reply { return reply{} }

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func TestRootGrowsToTheBootDisk(t *testing.T) {
	t.Parallel()
	const (
		gib       = 1 << 30
		start     = 2048
		imageSize = 40*gib - 2<<20
		filled    = 100*gib - 2<<20
		partition = "sfdisk --no-reread --no-tell-kernel --force -N 2 /dev/sda"
		mapping   = "cryptsetup resize --key-file /crypto_keyfile.bin root"
	)
	for name, tc := range map[string]struct {
		size, disk int
		device     string
		fail       string
		exit       int
		steps      []string
	}{
		"larger disk":         {imageSize, 100 * gib, "", "", 0, []string{partition, "partx --update --nr 2 /dev/sda", mapping, "btrfs filesystem resize max /"}},
		"uneven disk":         {imageSize, 100*gib + 300<<10 + 512, "", "", 0, []string{partition, "partx --update --nr 2 /dev/sda", mapping, "btrfs filesystem resize max /"}},
		"already filled":      {filled, 100 * gib, "", "", 0, []string{mapping, "btrfs filesystem resize max /"}},
		"smaller disk":        {filled, 40 * gib, "", "", 0, []string{mapping, "btrfs filesystem resize max /"}},
		"table not written":   {imageSize, 100 * gib, "", "sfdisk", 3, []string{partition}},
		"key does not unlock": {filled, 100 * gib, "", "cryptsetup", 3, []string{mapping}},
		"not encrypted":       {imageSize, 100 * gib, "/dev/sda2", "", 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			change := func(c call) reply {
				if c.Tool == "sfdisk" && c.Stdin != ", "+strconv.Itoa(filled/512)+"\n" {
					t.Errorf("wrote the partition %q", c.Stdin)
				}
				if c.Tool == tc.fail {
					return reply{Exit: 3}
				}
				return reply{}
			}
			result := scripttest.Script{Path: source(t, "octo-grow-root"), Tools: fakes{
				"findmnt": func(call) reply {
					if tc.device != "" {
						return scripttest.Out(tc.device + "[/@]\n")
					}
					return scripttest.Out("/dev/mapper/root[/@]\n")
				},
				"lsblk": func(c call) reply {
					switch {
					case c.Has("NAME,FSTYPE /dev/sda2"):
						return scripttest.Out("/dev/sda2 btrfs\n/dev/sda \n")
					case c.Has("NAME,FSTYPE"):
						return scripttest.Out("/dev/mapper/root btrfs\n/dev/sda2 crypto_LUKS\n/dev/sda \n")
					case c.Has("/dev/sda2"):
						return scripttest.Out(fmt.Sprintf("sda 2 %d %d\n", start, tc.size))
					}
					return scripttest.Out(fmt.Sprintln(tc.disk))
				},
				"sfdisk": change, "partx": change, "cryptsetup": change, "btrfs": change,
			}}.Run(t)
			var steps []string
			for _, c := range result.Calls {
				if c.Tool != "findmnt" && c.Tool != "lsblk" {
					steps = append(steps, c.String())
				}
			}
			if result.Exit != tc.exit || !slices.Equal(steps, tc.steps) {
				t.Errorf("exit %d after %q, want %d after %q\n%s", result.Exit, steps, tc.exit, tc.steps, result.Output())
			}
			if tc.device != "" {
				result.Refused(t, "not a LUKS volume")
			}
		})
	}
}

const homeUUID = "owned-home-uuid"

// homeDisk is a VM whose home disk may be blank, kept from an earlier VM, or not the expected one.
type homeDisk struct {
	device, state, user string
	format              string // file system on the disk, empty when it is blank
	probe               int    // exit code of the probe of a disk that has a file system
	mounts              map[string]string
	wanted              int      // exit code of the desktop selector
	restore             []string // answers of the metadata server, the last one repeated; "" is no answer
	asked               int
}

func newHomeDisk(t *testing.T, format string) *homeDisk {
	root := t.TempDir()
	d := &homeDisk{device: filepath.Join(root, "device"), state: filepath.Join(root, "state"), user: filepath.Join(root, "octo"), format: format,
		mounts: map[string]string{}, restore: []string{"not found\n404"}}
	nodetest.Write(t, d.device, "", 0o600)
	nodetest.Write(t, filepath.Join(d.user, ".bashrc"), "image default", 0o600)
	return d
}

// kept puts files on a home disk that was used before.
func (d *homeDisk) kept(t *testing.T, files map[string]string) *homeDisk {
	for name, content := range files {
		nodetest.Write(t, filepath.Join(d.state, name), content, 0o600)
	}
	return d
}

func (d *homeDisk) gate() string { return filepath.Join(d.state, "home-restore.gate") }

func (d *homeDisk) boot(t *testing.T) scripttest.Result {
	t.Helper()
	return scripttest.Script{
		Path: source(t, "octo-home-disk"),
		Env: map[string]string{
			"OCTO_HOME_DEVICE": d.device, "OCTO_VM_STATE_ROOT": d.state, "OCTO_USER_HOME": d.user, "OCTO_HOME_DEVICE_WAIT_SECONDS": "1",
			"OCTO_DESKTOP_WANTED": "desktop-wanted", "OCTO_HOME_RESTORE_ATTEMPTS": "2", "OCTO_HOME_RESTORE_RETRY_SECONDS": "0",
		},
		Tools: fakes{
			"blkid": func(c call) reply {
				switch {
				case c.Has("UUID"):
					return scripttest.Out(homeUUID + "\n")
				case d.format == "" && d.probe == 0:
					return reply{Exit: 2}
				}
				return reply{Stdout: d.format + "\n", Exit: d.probe}
			},
			"mkfs.btrfs": func(call) reply { d.format = "btrfs"; return reply{} },
			"mountpoint": func(c call) reply {
				if d.mounts[c.Args[1]] == "" {
					return reply{Exit: 1}
				}
				return reply{}
			},
			"mount": func(c call) reply {
				from, to := c.Args[len(c.Args)-2], c.Args[len(c.Args)-1]
				if from == d.device && c.Has("-o noatime") {
					d.mounts[to] = homeUUID + " btrfs /"
				} else if path, inside := strings.CutPrefix(from, d.state); inside && c.Has("--bind") {
					d.mounts[to] = homeUUID + " btrfs " + path
				}
				return reply{}
			},
			"findmnt":        func(c call) reply { return scripttest.Out(d.mounts[c.Args[len(c.Args)-1]] + "\n") },
			"btrfs":          quiet,
			"desktop-wanted": func(call) reply { return reply{Exit: d.wanted} },
			"curl": func(c call) reply {
				answer := d.restore[min(d.asked, len(d.restore)-1)]
				d.asked++
				if !strings.HasSuffix(c.String(), "/instance/attributes/octogee-home-restore") || answer == "" {
					return reply{Exit: 7}
				}
				return scripttest.Out(answer)
			},
		},
	}.Run(t)
}

// holds compares a file in the desktop home on the disk. Empty content means that there is no home.
func (d *homeDisk) holds(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(d.state, "desktop-home", name)
	if content == "" {
		if exists(path) {
			t.Error("made a desktop home")
		}
	} else if got := nodetest.Read(t, path); got != content {
		t.Errorf("%s is %q, want %q", name, got, content)
	}
}

func TestBlankHomeDiskBecomesTheDesktopHome(t *testing.T) {
	t.Parallel()
	d := newHomeDisk(t, "")
	d.boot(t).Succeeded(t).Ordered(t, "mkfs.btrfs -q -L octogee-home "+d.device, "mount -o noatime "+d.device+" "+d.state, "btrfs filesystem resize max "+d.state,
		"curl", "mount --bind "+d.state+"/desktop-home "+d.user)
	d.holds(t, ".bashrc", "image default")
	if exists(d.gate()) {
		t.Error("waits for a restore that nobody asked for")
	}

	nodetest.Write(t, filepath.Join(d.state, "desktop-home/.bashrc"), "user edit", 0o600)
	d.boot(t).Succeeded(t).Never(t, "mount -")
	d.mounts = map[string]string{}
	again := d.boot(t).Succeeded(t)
	again.Ordered(t, "mount -o noatime", "btrfs filesystem resize max", "mount --bind")
	again.Never(t, "mkfs")
	again.Never(t, "curl")
	d.holds(t, ".bashrc", "user edit")
}

func TestHomeOfAnEarlierDesktopKeepsItsFiles(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("cp -n fails on macOS when it keeps a file")
	}
	t.Parallel()
	d := newHomeDisk(t, "btrfs").kept(t, map[string]string{".octogee-home-layout.json": `{"version": 1}`, "desktop-home/.bashrc": "my shell"})
	nodetest.Write(t, filepath.Join(d.user, ".profile"), "image default", 0o600)
	d.boot(t).Succeeded(t)
	d.holds(t, ".bashrc", "my shell")
	d.holds(t, ".profile", "image default")
	if err := os.Remove(filepath.Join(d.state, "desktop-home/.profile")); err != nil {
		t.Fatal(err)
	}
	d.boot(t).Succeeded(t)
	if exists(filepath.Join(d.state, "desktop-home/.profile")) {
		t.Error("added the image's files again")
	}
}

func TestFreshHomeWaitsForItsCheckpoint(t *testing.T) {
	t.Parallel()
	const checkpoint, none = "checkpoint\n200", "not found\n404"
	for name, tc := range map[string]struct {
		wanted  int
		answers []string
		gated   bool
		refusal string
		asked   int
	}{
		"restores":          {0, []string{checkpoint}, true, "", 1},
		"restores with X11": {1, []string{checkpoint}, true, "", 1},
		"after an error":    {0, []string{"unavailable\n503", checkpoint}, true, "", 2},
		"after an outage":   {0, []string{"", checkpoint}, true, "", 2},
		"no restore":        {0, []string{"slow down\n429", none}, false, "", 2},
		"outage":            {0, []string{""}, false, "after 2 attempts: metadata server unreachable", 2},
		"errors":            {0, []string{"boom\n500"}, false, "after 2 attempts: octogee-home-restore answered HTTP 500: boom", 2},
		"unknown request":   {0, []string{"yes\n200"}, false, "unexpected octogee-home-restore (HTTP 200): yes", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newHomeDisk(t, "")
			d.wanted, d.restore = tc.wanted, tc.answers
			result := d.boot(t)
			if tc.refusal == "" {
				result.Succeeded(t)
				d.holds(t, ".bashrc", "image default")
			} else {
				result.Refused(t, tc.refusal).Never(t, "--bind")
				d.holds(t, "", "")
			}
			if exists(d.gate()) != tc.gated || d.asked != tc.asked {
				t.Errorf("gated %t after %d questions", exists(d.gate()), d.asked)
			}
		})
	}

	interrupted := newHomeDisk(t, "btrfs").kept(t, map[string]string{"desktop-home/.bashrc": "restored", "home-restore.gate": ""})
	interrupted.boot(t).Succeeded(t).Never(t, "curl")
	if !exists(interrupted.gate()) {
		t.Error("a reboot opened the gate of an unfinished restore")
	}
}

func TestX11HomeStaysWithItsGateway(t *testing.T) {
	t.Parallel()
	d := newHomeDisk(t, "")
	d.wanted = 1
	d.boot(t).Succeeded(t).Never(t, "--bind")
	d.holds(t, ".bashrc", "image default")
	d.mounts[d.user] = homeUUID + " btrfs /desktop-home"
	d.boot(t).Refused(t, "is bound to the home disk")
	d.wanted = 255
	delete(d.mounts, d.user)
	d.boot(t).Refused(t, "cannot tell which desktop this computer runs").Never(t, "--bind")
	if !exists(scripttest.Path(programs + "octo-desktop-wanted")) {
		t.Error("the image has no desktop selector")
	}
}

func TestHomeDiskRefusesAnotherDisk(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change  func(*homeDisk)
		refusal string
	}{
		"other file system":     {func(d *homeDisk) { d.format = "ext4" }, "holds ext4, not btrfs; refusing to mount or format it"},
		"unreadable":            {func(d *homeDisk) { d.probe = 4 }, "blkid could not probe"},
		"not attached":          {func(d *homeDisk) { d.device += "-missing" }, "is not attached"},
		"other state disk":      {func(d *homeDisk) { d.mounts[d.state] = "another-uuid btrfs /" }, "does not match the attached home"},
		"other state directory": {func(d *homeDisk) { d.mounts[d.state] = homeUUID + " btrfs /another" }, "does not match the attached home"},
		"other home disk":       {func(d *homeDisk) { d.mounts[d.user] = "another-uuid btrfs /desktop-home" }, "does not match the attached home"},
		"other home directory":  {func(d *homeDisk) { d.mounts[d.user] = homeUUID + " btrfs /wrong" }, "does not match the attached home"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newHomeDisk(t, "btrfs")
			tc.change(d)
			result := d.boot(t).Refused(t, tc.refusal)
			result.Never(t, "mkfs")
			result.Never(t, "--bind")
			d.holds(t, "", "")
		})
	}
}
