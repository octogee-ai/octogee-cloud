package installer

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// host is a machine with only the given tools, and a checkout whose recipes record that they ran.
type host struct {
	checkout, home string
	env            map[string]string
	tools          map[string]func(call) reply
}

func newHost(t *testing.T, kernel, release string, tools ...string) *host {
	h := &host{checkout: t.TempDir(), home: t.TempDir(), tools: map[string]func(call) reply{}}
	base := t.TempDir()
	for _, name := range []string{"bash", "cat", "dirname", "grep", "mkdir", "printenv"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}
	h.env = map[string]string{"PATH": base, "HOME": h.home, "OCTOGEE_CLOUD_NO_PROMPT": "1"}
	for _, tool := range append(tools, "recipe") {
		h.tools[tool] = func(call) reply { return reply{} }
	}
	h.tools["uname"] = func(c call) reply {
		if c.Has("-r") {
			return scripttest.Out(release + "\n")
		}
		return scripttest.Out(kernel + "\n")
	}
	populate(t, h.checkout)
	content, err := os.ReadFile(scripttest.Path("install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.checkout, "install.sh"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}

func populate(t testing.TB, checkout string) {
	for _, name := range []string{"lib", "local/up", "local/check", "cloud/gcp", "cloud/aws"} {
		path := filepath.Join(checkout, "deploy", name+".sh")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(path, []byte("recipe "+name+` "$0" "$(cat)"`), 0o600); err != nil {
			t.Error(err)
		}
	}
}

func (h *host) install(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	return scripttest.Script{Path: filepath.Join(h.checkout, "install.sh"), Args: args, Env: h.env, Tools: h.tools, Stdin: "typed ahead"}.Run(t)
}

// pipe runs the installer the way that "curl | bash" does.
func (h *host) pipe(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pipe.sh")
	if err := os.WriteFile(path, []byte(`bash -s -- "$@" < "$INSTALLER"`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.env["INSTALLER"] = scripttest.Path("install.sh")
	return scripttest.Script{Path: path, Args: args, Env: h.env, Tools: h.tools}.Run(t)
}

func recipes(result scripttest.Result) []string {
	var ran []string
	for _, c := range result.Matching("recipe ") {
		ran = append(ran, c.Args[0]+strings.Join(c.Args[2:], " "))
	}
	return ran
}

const archRelease = "6.17.0-arch1-1"

var (
	localTools = []string{"docker", "kind", "kubectl", "helm", "openssl", "curl", "git"}
	gcpTools   = []string{"gcloud", "gke-gcloud-auth-plugin", "kubectl", "helm", "openssl", "curl", "git"}
	awsTools   = []string{"aws", "eksctl", "kubectl", "helm", "openssl", "curl", "git"}
	gcp        = map[string]string{"DOMAIN": "platform.example.com", "ACME_EMAIL": "ops@example.com", "GCP_PROJECT": gcpProject}
	aws        = map[string]string{"DOMAIN": "platform.example.com", "ACME_EMAIL": "ops@example.com", "AWS_REGION": awsRegion}
)

func TestInstallerRefusesAnUnreadyMachine(t *testing.T) {
	t.Parallel()
	expired := func(c call) reply {
		if c.Has("auth") || c.Has("sts") {
			return scripttest.Fail("expired")
		}
		return reply{}
	}
	with := func(base map[string]string, name, value string) map[string]string {
		changed := maps.Clone(base)
		changed[name] = value
		return changed
	}
	for name, tc := range map[string]struct {
		kernel, release, target string
		tools                   []string
		env                     map[string]string
		fakes                   map[string]func(call) reply
		want                    []string
	}{
		"Git Bash":           {kernel: "MINGW64_NT-10.0", target: "local", want: []string{"WSL2", "wsl --install"}},
		"another system":     {kernel: "FreeBSD", target: "local", want: []string{"unsupported system FreeBSD"}},
		"unknown target":     {target: "azure", want: []string{"unknown target 'azure'"}},
		"no target":          {want: []string{"--target=slack or --target=teams"}},
		"pacman":             {target: "local", tools: []string{"pacman"}, want: []string{"sudo pacman -S --needed docker", "sudo pacman -S --needed kind", "sudo pacman -S --needed helm"}},
		"Homebrew":           {kernel: "Darwin", target: "enterprise-local", want: []string{"brew install kubernetes-cli", "brew install kind"}},
		"unreachable Docker": {release: "6.6.87.2-microsoft-standard-WSL2", target: "local", tools: localTools, fakes: map[string]func(call) reply{"docker": func(call) reply { return scripttest.Fail("no daemon") }}, want: []string{"Docker is not running", "WSL integration"}},
		"GCP settings":       {target: "gcp", tools: gcpTools, want: []string{"GCP_PROJECT is not set", "DOMAIN is not set", "ACME_EMAIL is not set"}},
		"domain as URL":      {target: "gcp", tools: gcpTools, env: with(gcp, "DOMAIN", "https://chat.example.com"), want: []string{"is not a valid domain"}},
		"one-word domain":    {target: "aws", tools: awsTools, env: with(aws, "DOMAIN", "platform"), want: []string{"is not a valid domain"}},
		"email":              {target: "aws", tools: awsTools, env: with(aws, "ACME_EMAIL", "ops"), want: []string{"is not an email address"}},
		"GCP sign-in":        {target: "gcp", tools: gcpTools, env: gcp, fakes: map[string]func(call) reply{"gcloud": expired}, want: []string{"gcloud auth login"}},
		"AWS sign-in":        {target: "aws", tools: awsTools, env: aws, fakes: map[string]func(call) reply{"aws": expired}, want: []string{"AWS credentials are missing or expired"}},
		"old Node.js":        {target: "slack", tools: []string{"node"}, fakes: map[string]func(call) reply{"node": func(call) reply { return reply{Exit: 1} }}, want: []string{"install Node.js 24"}},
		"no confirmation":    {target: "local", tools: localTools, want: []string{"nothing was installed; pass --yes"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kernel, release := tc.kernel, tc.release
			if kernel == "" {
				kernel = "Linux"
			}
			if release == "" {
				release = archRelease
			}
			h := newHost(t, kernel, release, tc.tools...)
			maps.Copy(h.env, tc.env)
			maps.Copy(h.tools, tc.fakes)
			args := []string{"--target=" + tc.target}
			if name != "no confirmation" {
				args = append(args, "--yes")
			}
			if ran := recipes(h.install(t, args...).Refused(t, tc.want...)); ran != nil {
				t.Errorf("ran %v", ran)
			}
		})
	}
}

func TestInstallerRunsTheRecipesOfTheTarget(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		target string
		tools  []string
		env    map[string]string
		shown  []string
		want   []string
	}{
		"local": {"local", localTools, map[string]string{"OPENAI_API_KEY": modelKey}, []string{"from your shell into the cluster: OPENAI_API_KEY\n"}, []string{"local/up", "local/check"}},
		"GCP":   {"enterprise-gcp", gcpTools, gcp, []string{"billable", "GKE cluster in region us-central1", "PostgreSQL 16 (REGIONAL)", "No model keys are set"}, []string{"cloud/gcp"}},
		"small": {"gcp", gcpTools, map[string]string{"DOMAIN": "platform.example.com", "ACME_EMAIL": "ops@example.com", "GCP_PROJECT": gcpProject, "GCP_ZONE": "us-central1-a", "SQL_AVAILABILITY": "ZONAL"}, []string{"GKE cluster in zone us-central1-a", "PostgreSQL 16 (ZONAL)"}, []string{"cloud/gcp"}},
		"AWS":   {"aws", awsTools, aws, []string{"billable", "AWS region " + awsRegion}, []string{"cloud/aws"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t, "Linux", archRelease, tc.tools...)
			maps.Copy(h.env, tc.env)
			if ran := recipes(h.install(t, "--target="+tc.target, "--check-only").Succeeded(t)); ran != nil {
				t.Errorf("a check ran %v", ran)
			}
			result := h.install(t, "--target="+tc.target, "--yes").Succeeded(t)
			if ran := recipes(result); !slices.Equal(ran, tc.want) {
				t.Errorf("ran %q, want %q with an empty stdin", ran, tc.want)
			}
			for _, shown := range tc.shown {
				if !strings.Contains(result.Stdout, shown) {
					t.Errorf("does not show %q:\n%s", shown, result.Stdout)
				}
			}
			if strings.Contains(result.Output(), modelKey) {
				t.Error("printed a model key")
			}
			for _, c := range result.Matching("recipe cloud") {
				for setting, value := range tc.env {
					if c.Getenv(setting) != value {
						t.Errorf("the recipe got %s=%q", setting, c.Getenv(setting))
					}
				}
			}
		})
	}
}

func TestInstallerStartsTheConnectorOfTheChannel(t *testing.T) {
	t.Parallel()
	for setting, target := range map[string]string{"SLACK_CHANNEL_ID": "slack", "MSTEAMS_CHANNEL_ID": "teams"} {
		h := newHost(t, "Linux", archRelease, "node")
		h.env[setting] = "channel"
		for argument, want := range map[string]string{"--check-only": target + " --check-only", "--yes": target} {
			started := h.install(t, argument).Succeeded(t).Matching("deploy/connectors/start.mjs")
			if len(started) != 1 || !strings.HasSuffix(started[0].String(), "start.mjs "+want) {
				t.Errorf("%s with %s started %v", argument, setting, started)
			}
		}
	}
}

func TestPipedInstallerClonesFirst(t *testing.T) {
	t.Parallel()
	h := newHost(t, "Linux", archRelease, localTools...)
	h.tools["git"] = func(c call) reply {
		if !c.Has("clone", "--branch main --") {
			t.Errorf("unexpected call: %s", c)
		}
		populate(t, c.Args[len(c.Args)-1])
		return reply{}
	}
	result := h.pipe(t, "--target=local", "--yes").Succeeded(t)
	if ran := result.Matching("recipe ", filepath.Join(h.home, "octogee-cloud")); len(ran) != 2 {
		t.Errorf("ran %v from the clone", ran)
	}

	h.pipe(t, "--target=local", "--yes").Refused(t, "is not a git checkout").Never(t, "recipe ")
	h.env["OCTOGEE_CLOUD_DIR"] = filepath.Join(h.home, "other")
	for _, setting := range []string{"OCTOGEE_CLOUD_REF", "OCTOGEE_CLOUD_REPOSITORY"} {
		h.env[setting] = "--upload-pack=id"
		h.pipe(t, "--target=local", "--yes").Refused(t, "invalid "+setting).Never(t, "git ")
		delete(h.env, setting)
	}
}
