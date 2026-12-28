package release

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	repository = "octogee-ai/octogee-cloud"
	shared     = "Kind smoke (amd64)"
	isolated   = "Kind isolated gateway smoke (amd64)"
)

var (
	commit = strings.Repeat("a", 40)
	older  = strings.Repeat("b", 40)
	oldest = strings.Repeat("c", 40)
)

func title(sha string) string { return "Kind smoke at " + sha }

func github(t *testing.T, tool string, gh func(scripttest.Call) scripttest.Reply, args ...string) scripttest.Result {
	t.Helper()
	return nodetest.Tool(t, tool, scripttest.Script{Args: append(args, "--repository="+repository), Tools: map[string]func(scripttest.Call) scripttest.Reply{"gh": gh}})
}

func TestReleasesOnlyACommitWhoseSmokesPassed(t *testing.T) {
	type jobs map[string]string
	passed := jobs{shared: "success", isolated: "success"}
	run := func(id int, title string) map[string]any {
		return map[string]any{"databaseId": id, "displayTitle": title}
	}
	for name, test := range map[string]struct {
		sha     string
		titles  []string
		jobs    []jobs
		run     string
		refusal []string
	}{
		"newer run failed":       {commit, []string{title(commit), title(commit)}, []jobs{{shared: "failure", isolated: "success"}, passed}, "2", nil},
		"other smokes unsettled": {commit, []string{title(commit)}, []jobs{{shared: "success", isolated: "success", "Upgrade smoke (amd64)": "failure"}}, "1", nil},
		"one smoke failed":       {commit, []string{title(commit)}, []jobs{{shared: "failure", isolated: "success"}}, "", []string{"kind-smoke.yml", commit, shared + ": failure", isolated + ": success"}},
		"other smoke failed":     {commit, []string{title(commit)}, []jobs{{shared: "success", isolated: "failure"}}, "", []string{shared + ": success", isolated + ": failure"}},
		"one smoke unfinished":   {commit, []string{title(commit)}, []jobs{{shared: "success"}}, "", []string{isolated + ": not finished"}},
		"other commit":           {commit, []string{title(older)}, []jobs{passed}, "", []string{commit, "it has not run there"}},
		"diagnostic run":         {commit, []string{title(commit) + " (Luna diagnostic)"}, []jobs{passed}, "", []string{"it has not run there"}},
		"short commit":           {"abc1234", nil, nil, "", []string{"full 40-character SHA"}},
	} {
		t.Run(name, func(t *testing.T) {
			runs := []map[string]any{}
			for i, title := range test.titles {
				runs = append(runs, run(i+1, title))
			}
			result := github(t, "scripts/ci/release-runs.mjs", func(call scripttest.Call) scripttest.Reply {
				var id int
				if _, err := fmt.Sscan(call.Args[2], &id); err != nil {
					return scripttest.Fail(err.Error())
				}
				answer := []map[string]string{}
				for name, conclusion := range test.jobs[id-1] {
					answer = append(answer, map[string]string{"name": name, "conclusion": conclusion})
				}
				return scripttest.Out(nodetest.JSON(t, answer))
			}, "--sha="+test.sha, "--runs="+nodetest.File(t, "runs.json", nodetest.JSON(t, runs)))
			if test.refusal != nil {
				result.Refused(t, test.refusal...)
			} else if result.Succeeded(t); result.Stdout != test.run+"\n" {
				t.Errorf("released on run %q, want %s", result.Stdout, test.run)
			}
		})
	}
	workflow := nodetest.Read(t, scripttest.Path(".github/workflows/kind-smoke.yml"))
	if !regexp.MustCompile(`(?m)^run-name: Kind smoke at \$\{\{ github\.event\.workflow_run\.head_sha \|\| inputs\.sha \}\}\$\{\{ inputs\.luna_diagnostic && ' \(Luna diagnostic\)' \|\| '' \}\}$`).MatchString(workflow) {
		t.Error("the Kind smoke workflow does not name its runs as the release looks them up")
	}
	for _, name := range []string{shared, isolated} {
		if !strings.Contains(workflow, "\n    name: "+name+"\n") {
			t.Errorf("the Kind smoke workflow has no %q job", name)
		}
	}
}

func TestUpgradesFromTheNewestEarlierBuildThatPassed(t *testing.T) {
	newest := strings.Repeat("d", 40)
	builds := []string{commit, newest, older, oldest}
	type state struct {
		candidate     string
		smokes        map[string]string
		expired, down bool
		outdated      string
	}
	asked := map[string]int{}
	find := func(s state) scripttest.Result {
		clear(asked)
		return github(t, "scripts/ci/previous-build.mjs", func(call scripttest.Call) scripttest.Reply {
			for _, workflow := range []string{"build-main.yml", "kind-smoke.yml"} {
				if !call.Has("--workflow=" + workflow) {
					continue
				}
				if asked[workflow]++; workflow == s.outdated && asked[workflow] == 1 {
					return scripttest.Out(nodetest.JSON(t, []map[string]any{{"databaseId": 1, "headSha": strings.Repeat("e", 40)}}))
				}
			}
			switch {
			case s.down:
				return scripttest.Fail("HTTP 502")
			case call.Has("--workflow=build-main.yml"):
				rows := []map[string]any{}
				for i, sha := range builds {
					rows = append(rows, map[string]any{"databaseId": 100 + i, "headSha": sha})
				}
				return scripttest.Out(nodetest.JSON(t, rows))
			case call.Has("--workflow=kind-smoke.yml"):
				rows := []map[string]string{}
				for title, conclusion := range s.smokes {
					rows = append(rows, map[string]string{"displayTitle": title, "status": "completed", "conclusion": conclusion})
				}
				return scripttest.Out(nodetest.JSON(t, rows))
			case strings.Contains(call.String(), "/compare/"+newest):
				return scripttest.Out("diverged\n")
			case strings.Contains(call.String(), "/compare/"):
				return scripttest.Out("ahead\n")
			case strings.Contains(call.String(), "/artifacts") && !s.expired:
				return scripttest.Out("7\n")
			}
			return scripttest.Reply{}
		}, "--candidate="+s.candidate, "--pause=0")
	}
	for name, test := range map[string]struct {
		state   state
		want    string
		refusal []string
		asked   int
	}{
		"newest ancestor": {state{candidate: commit, smokes: map[string]string{title(older): "success", title(oldest): "success", title(newest): "success"}}, "sha=" + older + "\nrun-id=102\n", nil, 1},
		"newest failed":   {state{candidate: commit, smokes: map[string]string{title(older): "failure", title(oldest): "success"}}, "sha=" + oldest + "\nrun-id=103\n", nil, 1},
		"diagnostic only": {state{candidate: commit, smokes: map[string]string{title(older) + " (Luna diagnostic)": "success", title(oldest): "success"}}, "sha=" + oldest + "\nrun-id=103\n", nil, 1},
		"outdated builds": {state{candidate: commit, smokes: map[string]string{title(older): "success"}, outdated: "build-main.yml"}, "sha=" + older + "\nrun-id=102\n", nil, 2},
		"outdated smokes": {state{candidate: commit, smokes: map[string]string{title(older): "success"}, outdated: "kind-smoke.yml"}, "sha=" + older + "\nrun-id=102\n", nil, 2},
		"none passed":     {state{candidate: commit, smokes: map[string]string{title(older): "failure"}}, "", []string{"passing Kind smoke", older, oldest}, 5},
		"manifest gone":   {state{candidate: commit, smokes: map[string]string{title(older): "success", title(oldest): "success"}, expired: true}, "", []string{"run 102", "image-manifest-" + older, "expired or is missing"}, 1},
		"GitHub down":     {state{candidate: commit, down: true}, "", []string{"HTTP 502"}, 1},
		"short candidate": {state{candidate: "abc1234"}, "", []string{"full 40-character SHA"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			result := find(test.state)
			if test.refusal != nil {
				result.Refused(t, test.refusal...)
			} else if result.Succeeded(t); result.Stdout != test.want {
				t.Errorf("printed %q, want %q", result.Stdout, test.want)
			}
			if asked["build-main.yml"] != test.asked {
				t.Errorf("searched %d times, want %d", asked["build-main.yml"], test.asked)
			}
		})
	}
}

func TestWritesReleaseNotesFromTheImagesAndTheTag(t *testing.T) {
	digest := "sha256:" + strings.Repeat("1", 64)
	write := func(tag, fleet, sha, digest, message string) scripttest.Result {
		manifest := map[string]any{"sha": sha, "registry": "registry.example/octogee", "images": map[string]any{
			"octogee-api": map[string]any{"digest": digest, "platforms": map[string]string{"linux/amd64": digest}},
		}}
		return nodetest.Tool(t, "scripts/ci/release-notes.mjs", scripttest.Script{Args: []string{
			"--tag=" + tag, "--fleet=" + fleet, "--manifest=" + nodetest.File(t, "manifest.json", nodetest.JSON(t, manifest)), "--tag-message=" + nodetest.File(t, "message", message),
		}})
	}
	record := "GKE install guide: 2026-12-01 " + commit
	notes := write("v0.4.0", "v0.2.1", commit, digest, "Release\n\n"+record+"\n").Succeeded(t).Stdout
	for _, want := range []string{
		"v0.4.0 is commit " + commit, "git clone --branch v0.4.0 ", "octogee-fleet@v0.2.1", "at " + commit + " on 2026-12-01",
		"| `registry.example/octogee/octogee-api:v0.4.0` | `" + digest + "` | linux/amd64 |",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes lack %q", want)
		}
	}
	if plain := write("v0.4.0", "v0.2.1", commit, digest, "Release\n").Succeeded(t).Stdout; strings.Contains(plain, "followed end to end") {
		t.Error("the notes claim a GKE install the tag does not record")
	}
	for name, test := range map[string]struct {
		result scripttest.Result
		reason string
	}{
		"tag":              {write("0.4.0", "v0.2.1", commit, digest, ""), "release tag looks like"},
		"fleet version":    {write("v0.4.0", "main", commit, digest, ""), "octogee-fleet release version"},
		"short commit":     {write("v0.4.0", "v0.2.1", "abc1234", digest, ""), "no full commit SHA"},
		"missing digest":   {write("v0.4.0", "v0.2.1", commit, "", ""), "no index digest for octogee-api"},
		"other commit":     {write("v0.4.0", "v0.2.1", older, digest, record), "not the tagged commit"},
		"malformed record": {write("v0.4.0", "v0.2.1", commit, digest, "GKE install guide: yesterday"), "Record a GKE run"},
		"two records":      {write("v0.4.0", "v0.2.1", commit, digest, record+"\n"+record), "Record a GKE run"},
	} {
		t.Run(name, func(t *testing.T) { test.result.Refused(t, test.reason) })
	}
}
