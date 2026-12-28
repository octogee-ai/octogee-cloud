package operator

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// library runs a body against files of scripts/lib, as an operator script would source them.
func library(t *testing.T, files, body string, fakes tools, args ...string) scripttest.Result {
	t.Helper()
	text := "set -euo pipefail\n"
	for _, file := range strings.Fields(files) {
		text += "source '" + scripttest.Path("scripts/lib", file+".sh") + "'\n"
	}
	path := filepath.Join(t.TempDir(), "caller.sh")
	write(t, path, text+body+"\n")
	return scripttest.Script{Path: path, Args: args, Env: map[string]string{"TARGET_REGION": "us-west1"}, Tools: fakes}.Run(t)
}

func TestReplacedSecretVersionsAreDestroyed(t *testing.T) {
	t.Parallel()
	const key, older, newer = "data/API_KEY", "older secret payload", "newer secret payload"
	live := func(payloads ...string) []secretVersion {
		var versions []secretVersion
		for _, payload := range payloads {
			versions = append(versions, secretVersion{"ENABLED", payload})
		}
		return versions
	}
	gone := func(count int, newest string) []secretVersion {
		return append(slices.Repeat([]secretVersion{{"DESTROYED", older}}, count), secretVersion{"ENABLED", newest})
	}
	for name, tc := range map[string]struct {
		before, after []secretVersion
		value, fail   string
		reasons       []string
		refused       bool
	}{
		"absent secret":                {value: newer, after: live(newer)},
		"unchanged value":              {before: live(older, newer), value: newer, after: live(older, newer)},
		"trailing newline added":       {before: live(older), value: older + "\n", after: gone(1, older+"\n")},
		"a disabled version":           {before: []secretVersion{{"ENABLED", older}, {"DISABLED", older}}, value: newer, after: gone(2, newer)},
		"more than ten versions":       {before: live(slices.Repeat([]string{older}, 11)...), value: newer, after: gone(11, newer)},
		"nothing accessible":           {before: []secretVersion{{"DESTROYED", older}}, value: newer, after: gone(1, newer)},
		"one version cannot be pruned": {before: live(older, older), value: newer, fail: "secrets versions destroy 1", after: append(live(older), gone(1, newer)...), reasons: []string{"Failed to destroy superseded Secret Manager version data/API_KEY/1", "Superseded Secret Manager versions remain for data/API_KEY"}},
		"versions cannot be listed":    {before: live(older), value: newer, fail: "secrets versions list", after: live(older, newer), reasons: []string{"Could not list Secret Manager versions for data/API_KEY"}},
		"value cannot be added":        {before: live(older), value: newer, fail: "secrets versions add", after: live(older), reasons: []string{"Could not add Secret Manager version for data/API_KEY"}, refused: true},
		"secret cannot be created":     {value: newer, fail: "secrets create", reasons: []string{"Could not create Secret Manager secret data/API_KEY"}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			marker := "payload of " + name
			own := func(value string) string { return strings.Replace(value, "secret payload", marker, 1) }
			for _, version := range [][]secretVersion{tc.before, tc.after} {
				for i := range version {
					version[i].payload = own(version[i].payload)
				}
			}
			manager := newSecretManager(nil)
			manager.fail = tc.fail
			if tc.before != nil {
				manager.secrets[key] = tc.before
			}
			result := library(t, "secret-manager-versions", `secret_manager_persist_value API_KEY "$1" data`, tools{"gcloud": manager.gcloud(t)}, own(tc.value))
			if refused := result.Exit != 0; refused != tc.refused {
				t.Errorf("exit %d\n%s", result.Exit, result.Output())
			}
			for _, reason := range tc.reasons {
				if !strings.Contains(result.Stderr, reason) {
					t.Errorf("stderr lacks %q:\n%s", reason, result.Stderr)
				}
			}
			if got := manager.secrets[key]; !slices.Equal(got, tc.after) {
				t.Errorf("versions %v, want %v", got, tc.after)
			}
			for _, c := range result.Calls {
				if slices.ContainsFunc(c.Args, func(arg string) bool { return strings.Contains(arg, marker) }) {
					t.Errorf("the value is visible in the process list: %s", c)
				}
			}
			leavesNoKeyFiles(t, result)
		})
	}
}

func TestEnvironmentFilesAreReadAsData(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "env")
	write(t, file, "# note\nQUOTED=\"two words\"\r\nSINGLE='it $HOME'\n BLANK=\nPRESET=\nTWICE=1\nTWICE=2\nBAD-NAME=x\nRUN=$(touch \""+file+".ran\")\nLAST=end")
	loaded := library(t, "shell-env", `export PRESET=kept; load_env_file "$1"; printf '%s|' "$QUOTED" "$SINGLE" "$PRESET" "$RUN" "$LAST" "${BLANK-unset}"`, nil, file).Succeeded(t)
	if want := `two words|it $HOME|kept|$(touch "` + file + `.ran")|end|unset|`; loaded.Stdout != want {
		t.Errorf("loaded %q, want %q", loaded.Stdout, want)
	}
	if _, err := os.Stat(file + ".ran"); !os.IsNotExist(err) {
		t.Errorf("ran a command from the file: %v", err)
	}
	const one = `read_env_file_value "$1" "$2"; printf '|%s' "${LAST-unset}"`
	if got := library(t, "shell-env", one, nil, file, "QUOTED").Succeeded(t).Stdout; got != "two words|unset" {
		t.Errorf("read %q", got)
	}
	for name, reason := range map[string]string{"TWICE": "found 2", "ABSENT": "found 0", "BLANK": "BLANK is empty", "BAD-NAME": "Invalid env key"} {
		library(t, "shell-env", one, nil, file, name).Refused(t, reason)
	}
}

func TestSavingAnEnvironmentValue(t *testing.T) {
	t.Parallel()
	const save = `save_env_file_value "$1" "$2" "$3"`
	directory := t.TempDir()
	file := filepath.Join(directory, "env")
	const before = "KEEP=\"a b\"\nTOKEN=1\nTOKEN_ID=7\nTOKEN=2\n"
	write(t, file, before)
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	library(t, "shell-env", save, tools{"awk": func(call) reply { return scripttest.Fail("read error") }}, file, "TOKEN", "3").Refused(t)
	library(t, "shell-env", save, nil, file, "TOKEN", "3\nINJECTED=1").Refused(t)
	library(t, "shell-env", save, nil, file, "TOK.N", "3").Refused(t)
	if got := read(t, file); got != before {
		t.Errorf("a refused save changed the file to %q", got)
	}
	library(t, "shell-env", save, nil, file, "TOKEN", "3").Succeeded(t)
	if got := read(t, file); got != "KEEP=\"a b\"\nTOKEN_ID=7\nTOKEN=3\n" {
		t.Errorf("saved %q", got)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v", info, err)
	}
	if left, err := filepath.Glob(filepath.Join(directory, "*")); err != nil || len(left) != 1 {
		t.Errorf("left %v %v", left, err)
	}
}

func TestExtensionsRunInOrderAndStopTheScript(t *testing.T) {
	t.Parallel()
	for kind, body := range map[string]string{
		"env":    `load_env_extensions "$1"; run_env_hooks ${ENV_VERIFY_SECTIONS[@]+"${ENV_VERIFY_SECTIONS[@]}"}; echo done`,
		"secret": `load_secret_extensions "$1"; run_secret_steps ${SECRET_SETUP_STEPS[@]+"${SECRET_SETUP_STEPS[@]}"}; echo "reason=$(secret_key_invalid_reason name key bad)$(secret_key_invalid_reason name key good)"; echo done`,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			file, list, reason := "env.sh", "ENV_VERIFY_SECTIONS", ""
			if kind == "secret" {
				file, list, reason = "secrets.sh", "SECRET_SETUP_STEPS", "reason=\n"
			}
			root := t.TempDir()
			run := func() scripttest.Result { return library(t, kind+"-extensions", body, nil, root) }
			if got, want := run().Succeeded(t).Stdout, "No "+kind+" extensions loaded\n"+reason+"done\n"; got != want {
				t.Errorf("without extensions: %q, want %q", got, want)
			}
			write(t, filepath.Join(root, "alpha", file), list+"+=(first second)\nfirst() { echo first; }\nsecond() { echo second; }\n")
			write(t, filepath.Join(root, "beta", file), list+"+=(third)\nthird() { echo third; }\nSECRET_KEY_VALIDATORS+=(check)\ncheck() { [[ $3 == good ]] || printf REFUSED; }\n")
			title := strings.ToUpper(kind[:1]) + kind[1:]
			if reason != "" {
				reason = "reason=REFUSED\n"
			}
			if got, want := run().Succeeded(t).Stdout, title+" extensions loaded: alpha beta\nfirst\nsecond\nthird\n"+reason+"done\n"; got != want {
				t.Errorf("with extensions: %q, want %q", got, want)
			}
			write(t, filepath.Join(root, "alpha", file), list+"+=(first)\nfirst() { return 3; }\n")
			if got := run(); got.Exit != 3 || strings.Contains(got.Stdout, "third") {
				t.Errorf("a failing step: exit %d\n%s", got.Exit, got.Output())
			}
		})
	}
}

func TestLaunchCompletenessCountsOnlyWhatTheTargetNeeds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		requirement, value, lifecycle, phase, want string
		failures                                   int
	}{
		{"launch", "set", "active", "launch", "✓", 0},
		{"launch", "", "active", "launch", "MISSING", 1},
		{"launch", "placeholder", "candidate", "bootstrap", "MISSING", 1},
		{"launch", "", "frozen", "launch", "target is not launchable", 0},
		{"post-bootstrap", "", "active", "bootstrap", "created after service bootstrap", 0},
		{"post-bootstrap", "", "active", "launch", "MISSING", 1},
		{"disabled", "", "active", "launch", "provider disabled", 0},
		{"optional", "", "active", "launch", "optional", 0},
	} {
		result := library(t, "secret-completeness", `RED= GREEN= YELLOW= NC= OCTOGEE_SECRET_COMPLETENESS_FAILURES=0
octogee_secret_completeness_entry name "$@"; echo "failures=$OCTOGEE_SECRET_COMPLETENESS_FAILURES"`, nil, tc.value, tc.requirement, tc.lifecycle, tc.phase).Succeeded(t)
		if !strings.Contains(result.Stdout, tc.want) || !strings.HasSuffix(result.Stdout, fmt.Sprintf("failures=%d\n", tc.failures)) {
			t.Errorf("%+v: %s", tc, result.Stdout)
		}
	}
}

func TestOpenAIKeyIsCheckedWithoutShowingIt(t *testing.T) {
	t.Parallel()
	const key = "example-openai-key"
	for name, tc := range map[string]struct {
		key    string
		answer reply
		reason string
	}{
		"accepted":        {key, scripttest.Out("200"), ""},
		"rejected":        {key, scripttest.Out("401"), "returned HTTP 401"},
		"unreachable":     {key, scripttest.Fail("could not resolve host"), "validation request failed"},
		"nothing to send": {"", scripttest.Out("200"), "requires a non-empty key"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := library(t, "openai-key-validation", `validate_openai_api_key "$1"`, tools{"curl": func(c call) reply {
				if c.Stdin != "Authorization: Bearer "+key+"\n" || !c.Has("--header @-", "https://api.openai.com/v1/models") {
					t.Errorf("sent %q with %s", c.Stdin, c)
				}
				return tc.answer
			}}, tc.key)
			if tc.reason == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			result.Never(t, key)
			if strings.Contains(result.Output(), key) {
				t.Errorf("printed the key:\n%s", result.Output())
			}
		})
	}
}

func TestGitHubCallbackCheck(t *testing.T) {
	t.Parallel()
	const callback = "https://api.example.test/api/connect/github/callback"
	const login = "302\r\nlocation: https://github.com/login?client_id=id\r\n"
	for name, tc := range map[string]struct {
		answer reply
		reason string
	}{
		"login page":             {scripttest.Out("HTTP/2 " + login), ""},
		"login page over HTTP/1": {scripttest.Out("HTTP/1.1 302 Found\r\nLocation: https://github.com/login?client_id=id\r\n"), ""},
		"behind a proxy":         {scripttest.Out("HTTP/1.1 200 Connection established\r\n\r\nHTTP/2 " + login), ""},
		"wrong callback":         {scripttest.Out("HTTP/2 302\r\nlocation: " + callback + "?error=redirect_uri_mismatch\r\n"), "register " + callback},
		"unknown application":    {scripttest.Out("HTTP/2 404\r\n"), "register " + callback},
		"unreachable":            {scripttest.Fail("timeout"), "Could not reach GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := library(t, "github-oauth-redirect", `github_oauth_verify_redirect id "$1" curl`, tools{"curl": func(call) reply { return tc.answer }}, callback)
			if tc.reason != "" {
				result.Refused(t, tc.reason)
			} else if !strings.Contains(result.Succeeded(t).Stdout, "Browser consent is required to prove callback registration") {
				t.Errorf("claims more than it checked:\n%s", result.Stdout)
			}
		})
	}
}

func TestPlatformDatabaseSecretIsWrittenOnceFromPrivateFiles(t *testing.T) {
	t.Parallel()
	const project = "data"
	for name, tc := range map[string]struct {
		arrange func(*secretManager, *cluster)
		reason  string
	}{
		"created":                 {func(*secretManager, *cluster) {}, ""},
		"unknown cluster state":   {func(_ *secretManager, k *cluster) { k.fail = "get secret" }, "Forbidden"},
		"unreadable password":     {func(m *secretManager, _ *cluster) { m.fail = "secrets versions access" }, "PERMISSION_DENIED"},
		"no private address":      {func(m *secretManager, _ *cluster) { m.address = "" }, "does not have exactly one private IPv4 address"},
		"two private addresses":   {func(m *secretManager, _ *cluster) { m.address = "10.0.0.1;10.0.0.2" }, "does not have exactly one private IPv4 address"},
		"forbidden cluster write": {func(_ *secretManager, k *cluster) { k.fail = "apply" }, "Forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			manager := newSecretManager(map[string]string{project + "/platform-state-postgres-migration-password": "migration secret payload", project + "/platform-state-postgres-runtime-password": "runtime secret payload"})
			namespace := &cluster{context: "context", namespace: "space", secrets: map[string]map[string]string{}}
			tc.arrange(manager, namespace)
			run := func() scripttest.Result {
				return library(t, "platform-state-postgres-secret", "materialize_platform_state_postgres_secret data database instance space context", tools{"gcloud": manager.gcloud(t), "kubectl": namespace.kubectl(t)})
			}
			result := run()
			leavesNoKeyFiles(t, result)
			result.Never(t, "secret payload")
			if strings.Contains(result.Output(), "secret payload") {
				t.Errorf("printed a password:\n%s", result.Output())
			}
			if tc.reason != "" {
				result.Refused(t, tc.reason)
				if len(namespace.secrets) != 0 {
					t.Errorf("wrote %v", namespace.secrets)
				}
				return
			}
			result.Succeeded(t)
			manager.secrets[project+"/platform-state-postgres-runtime-password"] = []secretVersion{{"ENABLED", "later secret payload"}}
			run().Succeeded(t)
			if got := namespace.secrets["platform-state-postgres"]["runtime-password"]; got != "runtime secret payload" {
				t.Errorf("a second run changed the password to %q", got)
			}
		})
	}
}
