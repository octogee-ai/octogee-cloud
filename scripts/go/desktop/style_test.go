package desktop

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	stockHyprland = "require(\"default.hypr.bootstrap\")\nrequire(\"hypr.bindings\")\n"
	familiar      = "octo-desktop.familiar"
	dock          = "rdf.dock"
	switcher      = "community.window-switcher"
)

// desk is the home directory of a desktop user on a machine with the shipped files.
type desk struct {
	*testing.T
	home, share string
	live        bool
}

func newDesk(t *testing.T) *desk {
	d := &desk{T: t, home: t.TempDir(), share: t.TempDir()}
	if err := os.CopyFS(filepath.Join(d.share, "octo-desktop"), os.DirFS(scripttest.Path("desktop/rootfs/usr/share/omarchy/octo-desktop"))); err != nil {
		t.Fatal(err)
	}
	nodetest.Write(t, filepath.Join(d.share, "config/omarchy/shell.json"), `{"version": 1, "bar": {"position": "top"}, "plugins": []}`, 0o600)
	d.write(".config/hypr/hyprland.lua", stockHyprland)
	return d
}

func (d *desk) path(name string) string { return filepath.Join(d.home, name) }
func (d *desk) plugin(id string) string { return d.path(".config/omarchy/plugins/" + id) }
func (d *desk) write(name, content string) {
	d.Helper()
	nodetest.Write(d, d.path(name), content, 0o600)
}
func (d *desk) read(name string) string { d.Helper(); return nodetest.Read(d, d.path(name)) }
func (d *desk) colors() string          { return d.read(".config/omarchy/themes/octogee/colors.toml") }

func (d *desk) style(args ...string) scripttest.Result {
	d.Helper()
	const theme = ".local/state/omarchy/current/theme.name"
	env := map[string]string{"HOME": d.home, "OMARCHY_PATH": d.share}
	if d.live {
		env["HYPRLAND_INSTANCE_SIGNATURE"] = "session"
	}
	return scripttest.Script{
		Path: installed(d, "bash"), Args: append([]string{scripttest.Path("desktop/rootfs/usr/local/bin/octo-desktop-style")}, args...), Env: env,
		Tools: fakes{
			"omarchy-theme-set": func(c call) reply {
				if headless := c.Getenv("OMARCHY_THEME_HEADLESS") == "1"; headless == d.live {
					d.Errorf("set the theme with headless=%t", headless)
				}
				d.write(theme, strings.ReplaceAll(strings.ToLower(c.Args[0]), " ", "-")+"\n")
				return reply{}
			},
			"hyprctl": func(c call) reply {
				if c.Has("plugin list") {
					return scripttest.Out("Plugin hyprbars\n")
				}
				return reply{}
			},
			"omarchy-shell": func(call) reply { return reply{} },
		},
	}.Run(d)
}

// state is the chosen style, the theme and the enabled plugins.
func (d *desk) state(style, theme string, plugins ...string) {
	d.Helper()
	if got := strings.TrimSpace(d.style("status").Succeeded(d).Stdout); got != style {
		d.Errorf("the style is %s, want %s", got, style)
	}
	if got := strings.TrimSpace(d.read(".local/state/omarchy/current/theme.name")); got != theme {
		d.Errorf("the theme is %s, want %s", got, theme)
	}
	shell := parsed(d, d.path(".config/omarchy/shell.json"))
	var enabled []string
	for _, plugin := range shell["plugins"].([]any) {
		enabled = append(enabled, plugin.(map[string]any)["id"].(string))
	}
	if !slices.Equal(enabled, plugins) {
		d.Errorf("enabled %v, want %v", enabled, plugins)
	}
	if loads := strings.Count(d.read(".config/hypr/hyprland.lua"), `require("`+familiar+`")`); (loads == 1) != (style == "familiar") || loads > 1 {
		d.Errorf("Hyprland loads the style %d times", loads)
	}
}

func TestFamiliarStyleIsAppliedOnce(t *testing.T) {
	t.Parallel()
	d := newDesk(t)
	d.style("apply").Succeeded(t)
	d.state("familiar", "octogee", dock, switcher)
	for _, id := range []string{dock, switcher} {
		if target, err := os.Readlink(d.plugin(id)); err != nil || target != filepath.Join(d.share, "octo-desktop/plugins", id) {
			t.Errorf("%s links to %s, %v", id, target, err)
		}
	}
	if bar := parsed(t, d.path(".config/omarchy/shell.json"))["bar"].(map[string]any); bar["position"] != "top" {
		t.Errorf("lost the stock bar: %v", bar)
	}
	d.write(".local/state/omarchy/current/theme.name", "nord\n")
	d.style("apply").Succeeded(t).Never(t, "omarchy-theme-set")
	d.state("familiar", "nord", dock, switcher)
}

func TestStockStyleRemovesOnlyWhatFamiliarAdded(t *testing.T) {
	t.Parallel()
	d := newDesk(t)
	d.write(".config/omarchy/plugins/"+dock+"/manifest.json", "{}")
	d.write(".config/omarchy/shell.json", `{"plugins": [{"id": "rdf.dock", "edge": "left"}, {"id": "acme.weather"}]}`)
	d.style("familiar").Succeeded(t)
	d.state("familiar", "octogee", dock, "acme.weather", switcher)
	if own, err := os.ReadDir(d.plugin(dock)); err != nil || len(own) != 1 {
		t.Errorf("the user's own plugin holds %v, %v", own, err)
	}
	d.write(".config/hypr/hyprland.lua", d.read(".config/hypr/hyprland.lua")+"require(\"hypr.mine\")\n")

	d.style("omarchy").Succeeded(t)
	d.state("omarchy", "tokyo-night", dock, "acme.weather")
	if exists(d.plugin(switcher)) || !exists(d.plugin(dock)+"/manifest.json") {
		t.Error("kept a shipped plugin or removed the user's own")
	}
	if config := d.read(".config/hypr/hyprland.lua"); config != stockHyprland+"\nrequire(\"hypr.mine\")\n" {
		t.Errorf("Hyprland loads\n%s", config)
	}
	d.style("apply").Succeeded(t)
	d.state("omarchy", "tokyo-night", dock, "acme.weather")

	d.style("familiar").Succeeded(t)
	d.write(".local/state/omarchy/current/theme.name", "nord\n")
	d.style("omarchy").Succeeded(t)
	d.state("omarchy", "nord", dock, "acme.weather")
}

func TestStyleChangesTheRunningSession(t *testing.T) {
	t.Parallel()
	d := newDesk(t)
	d.live = true
	d.style("familiar").Succeeded(t).Ordered(t, "omarchy-theme-set", "hyprctl reload", "rescanPlugins", "reloadConfig")
	d.style("omarchy").Succeeded(t).Ordered(t, "hyprctl plugin unload "+d.share+"/octo-desktop/hyprbars.so", "hyprctl reload")
}

func TestStyleAccent(t *testing.T) {
	t.Parallel()
	d := newDesk(t)
	shows := func(accent, selection string) {
		t.Helper()
		for _, line := range []string{`accent = "` + accent, `blue = "` + accent, `bright_blue = "` + accent, `selection = "` + selection} {
			if !strings.Contains("\n"+d.colors(), "\n"+line+"\"\n") {
				t.Errorf("no %s in\n%s", line, d.colors())
			}
		}
	}
	d.style("familiar").Succeeded(t)
	shows("#e74e3c", "#f8cac4")
	d.style("familiar", "--accent", "#0ea5e9").Succeeded(t)
	d.style("familiar").Succeeded(t)
	shows("#0ea5e9", "#b7e3f8")
	for _, accent := range []string{"blue", "#FFF", "#0EA5E9", "0ea5e9", ""} {
		d.style("familiar", "--accent", accent).Refused(t, "accent must be")
	}
	shows("#0ea5e9", "#b7e3f8")
	d.style("omarchy", "--accent", "#0ea5e9").Refused(t, "usage: octo-desktop-style")
	d.style("mac").Refused(t, "usage: octo-desktop-style")
}
