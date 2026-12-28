package desktop

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func installed(t testing.TB, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// linuxBash skips on macOS, whose own Bash is older than the one in the image.
func linuxBash(t testing.TB) {
	t.Helper()
	out, err := exec.Command("bash", "-c", "echo ${BASH_VERSINFO[0]}").Output()
	if err != nil {
		t.Fatal(err)
	}
	if major, _ := strconv.Atoi(strings.TrimSpace(string(out))); major < 5 {
		t.Skip("needs the Bash 5 of the desktop image")
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestBootEntryIsEnrolledForThisMachine(t *testing.T) {
	t.Parallel()
	const (
		current = "e1263785717d485eadd546d029f57eec"
		build   = "98ef3c4a73534d4c89f032d48ddb95fe"
		hash    = "ac4ebd48412c66a6e7ec7ee842962ae3"
	)
	menu := func(hash string, machines ...string) string {
		text := "timeout: 0\n"
		for _, machine := range machines {
			text += "/+Omarchy\ncomment: machine-id=" + machine + " order-priority=50\n  //linux-omarchy\n  path: boot():/EFI/Linux/omarchy_linux-omarchy.efi#" + hash + "\n"
		}
		return text
	}
	for name, tc := range map[string]struct{ menu, machine, refusal string }{
		"entry of the image build": {menu(hash, build), current, ""},
		"both entries":             {menu(hash, build, current), current, ""},
		"own entry":                {menu(hash, current), current, ""},
		"no entry":                 {menu(hash), current, "expected one OS entry"},
		"another kernel":           {menu(strings.Repeat("d", 32), build), current, "records hash dddd"},
		"no machine ID":            {menu(hash, build), "", "machine-id is not set yet"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			config, marker := filepath.Join(root, "limine.conf"), filepath.Join(root, "state/enrolled")
			nodetest.Write(t, config, tc.menu, 0o600)
			result := scripttest.Script{
				Path: installed(t, "bash"),
				Args: []string{scripttest.Path("desktop/image/rootfs/usr/local/bin/octo-limine-enroll")},
				Env:  map[string]string{"OCTO_LIMINE_CONF": config, "OCTO_LIMINE_MARKER": marker, "OCTO_LIMINE_UKI": filepath.Join(root, "omarchy_linux-omarchy.efi")},
				Tools: fakes{
					"cat":   func(call) reply { return scripttest.Out(tc.machine + "\n") },
					"sync":  func(call) reply { return reply{} },
					"b2sum": func(c call) reply { return scripttest.Out(hash + "  " + c.Args[0] + "\n") },
					"limine-entry-tool": func(c call) reply {
						entry := regexp.MustCompile(`/\+Omarchy\ncomment: machine-id=` + c.Flag("--remove-entry") + `.*\n.*\n.*\n`)
						nodetest.Write(t, config, entry.ReplaceAllString(nodetest.Read(t, config), ""), 0o600)
						return reply{}
					},
				},
			}.Run(t)
			if tc.refusal != "" {
				result.Refused(t, tc.refusal)
				if exists(marker) {
					t.Error("recorded the enrollment")
				}
				return
			}
			result.Succeeded(t)
			if got := nodetest.Read(t, config); got != menu(hash, current) || !exists(marker) {
				t.Errorf("the boot menu is\n%s", got)
			}
		})
	}
}

func TestSSHKeysFollowTheInstanceMetadata(t *testing.T) {
	t.Parallel()
	linuxBash(t)
	const (
		instance, shared, block = "instance/attributes/ssh-keys", "project/attributes/ssh-keys", "instance/attributes/block-project-ssh-keys"
		old                     = "ssh-ed25519 old\n"
	)
	expiring := func(key, expiry string) string {
		return fmt.Sprintf(`octo:ssh-ed25519 %s google-ssh {"userName":"octo","expireOn":%q}`, key, expiry)
	}
	type answer struct {
		code int
		body string
	}
	for name, tc := range map[string]struct {
		metadata      map[string]answer
		want, refusal string
	}{
		"last key removed":  {map[string]answer{instance: {200, ""}, shared: {200, ""}}, "", ""},
		"no key attributes": {nil, "", ""},
		"only this user":    {map[string]answer{instance: {200, "octo:ssh-ed25519 one\nother:ssh-ed25519 no"}, shared: {200, "octo:ssh-ed25519 one\nocto:ssh-ed25519 two"}}, "ssh-ed25519 one\nssh-ed25519 two\n", ""},
		"project blocked":   {map[string]answer{instance: {200, "octo:ssh-ed25519 one"}, shared: {200, "octo:ssh-ed25519 two"}, block: {200, "TRUE"}}, "ssh-ed25519 one\n", ""},
		"expired": {map[string]answer{instance: {200, expiring("gone", "2000-01-01T00:00:00+0000") + "\n" + expiring("active", "2099-01-01T00:00:00+0000")}},
			`expiry-time="20990101000000Z" ssh-ed25519 active google-ssh {"userName":"octo","expireOn":"2099-01-01T00:00:00+0000"}` + "\n", ""},
		"no expiry":       {map[string]answer{instance: {200, expiring("bad", "")}}, old, "invalid Google SSH expiration"},
		"bad expiry":      {map[string]answer{instance: {200, expiring("bad", "soon")}}, old, "invalid Google SSH expiration"},
		"bad block value": {map[string]answer{instance: {200, "octo:ssh-ed25519 one"}, block: {200, "maybe"}}, old, "invalid block-project-ssh-keys"},
		"no metadata":     {map[string]answer{"instance/id": {503, ""}, instance: {200, "octo:ssh-ed25519 one"}}, old, "refusing SSH admission"},
		"partial answer":  {map[string]answer{instance: {200, "octo:ssh-ed25519 one"}, shared: {503, "later"}}, old, "project/attributes/ssh-keys returned HTTP 503"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			keys := filepath.Join(home, ".ssh/authorized_keys")
			nodetest.Write(t, keys, old, 0o644)
			source := nodetest.Read(t, scripttest.Path("desktop/image/rootfs/usr/local/bin/octo-metadata-ssh-keys"))
			result := scripttest.Script{
				Path: nodetest.File(t, "keys.sh", strings.Replace(source, "home=/home/$user", "home="+home, 1)),
				Tools: fakes{
					"curl": func(c call) reply {
						if !c.Has("Metadata-Flavor: Google") {
							t.Errorf("unexpected call: %s", c)
						}
						_, path, _ := strings.Cut(c.Args[len(c.Args)-1], "/computeMetadata/v1/")
						found, set := tc.metadata[path]
						if !set && path == "instance/id" {
							found = answer{200, "123"}
						} else if !set {
							found = answer{404, "not found"}
						}
						if file := c.Flag("-o"); file != "" {
							nodetest.Write(t, file, found.body, 0o600)
							return scripttest.Out(strconv.Itoa(found.code))
						}
						if found.code != 200 {
							return reply{Exit: 22}
						}
						return scripttest.Out(found.body)
					},
					"install": func(c call) reply {
						mode, _ := strconv.ParseUint(c.Flag("-m"), 8, 32)
						if files := c.Operands("-m", "-o", "-g"); !c.Has("-d") {
							nodetest.Write(t, files[1], nodetest.Read(t, files[0]), fs.FileMode(mode))
						} else if err := os.Chmod(files[0], fs.FileMode(mode)); err != nil {
							t.Error(err)
						}
						if !c.Has("-o octo", "-g octo") {
							t.Errorf("another owner: %s", c)
						}
						return reply{}
					},
				},
			}.Run(t)
			if tc.refusal != "" {
				result.Refused(t, tc.refusal)
			} else {
				result.Succeeded(t)
				if info, err := os.Stat(keys); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("mode %v, %v", info.Mode(), err)
				}
			}
			if got := nodetest.Read(t, keys); got != tc.want {
				t.Errorf("admits %q, want %q", got, tc.want)
			}
		})
	}
}

func parsed(t testing.TB, path string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(nodetest.Read(t, path)), &value); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return value
}
