package installer

import (
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// recipe is one install recipe of deploy/ with the account and cluster that it works on.
type recipe struct {
	*installation
	path string
	kind *machine
	gcp  *google
}

func newRecipe(t *testing.T, name string) *recipe {
	home := t.TempDir()
	r := &recipe{path: "deploy/cloud/" + name + ".sh"}
	context := "arn:aws:eks:" + awsRegion + ":" + awsAccount + ":cluster/octogee-cloud"
	switch name {
	case "gcp":
		r.installation, r.gcp = newGKE(t)
		context = "gke_recipe"
	case "aws":
		r.installation, _ = newEKS(t)
	default:
		r.installation, r.kind = newKind(t)
		r.path, context = "deploy/local/up.sh", "kind-octogee-cloud"
	}
	r.context, r.kubeconfig = context, filepath.Join(home, ".kube", "octogee-cloud-"+name)
	r.env["HOME"], r.env["DOMAIN"], r.env["ACME_EMAIL"] = home, "platform.example.com", "ops@example.com"
	r.tools["curl"] = r.curl(t)
	return r
}

func (r *recipe) execute(t *testing.T, path string, args ...string) scripttest.Result {
	t.Helper()
	return scripttest.Script{Path: path, Args: args, Env: r.env, Tools: r.tools}.Run(t)
}

// curl reaches the chat server through a port-forward, and chat and git through their public routes.
func (r *recipe) curl(t testing.TB) func(call) reply {
	return func(c call) reply {
		address, admin := c.Args[len(c.Args)-1], r.secrets["platform-credentials"]["password"]
		session := strings.Contains(c.Files[c.Flag("-K")], "Authorization: Bearer session")
		switch {
		case strings.Contains(address, "sqladmin.googleapis.com/v1"):
			return scripttest.Out(`{"name":"op-1","status":"DONE"}`)
		case strings.HasSuffix(address, "/system/ping"), strings.HasSuffix(address, "/api/healthz"):
			return scripttest.Out(`{"status":"OK"}`)
		case strings.HasSuffix(address, "/api/v4/users") && !r.chat["user"] && strings.Contains(c.Stdin, `admin@`) && strings.HasSuffix(c.Stdin, `","username":"platformadmin","password":"`+admin+`"}`):
			r.chat["user"] = true
			return scripttest.Out(`{"id":"user-id"}`)
		case strings.HasSuffix(address, "/users/login") && r.chat["user"] && strings.Contains(c.Stdin, admin):
			return scripttest.Out("HTTP/1.1 200 OK\r\nToken: session\r\n\r\n{}")
		case strings.HasSuffix(address, "/users/username/agent") && session && r.chat["bot"]:
			return scripttest.Out(`{"id":"bot-id"}`)
		case strings.HasSuffix(address, "/bots") && session:
			r.chat["bot"] = true
			return scripttest.Out(`{"user_id":"bot-id"}`)
		case strings.HasSuffix(address, "/users/bot-id/tokens") && session:
			return scripttest.Out(`{"token":"bot token"}`)
		case !strings.HasSuffix(address, "/users/username/agent"):
			t.Errorf("unexpected call: %s", c)
		}
		return reply{Exit: 22}
	}
}

// keepsSecretsOffCommandLines checks what other programs on this machine and the cluster's audit log can read.
func (r *recipe) keepsSecretsOffCommandLines(t *testing.T, result scripttest.Result) {
	t.Helper()
	public := []string{"username", "endpoint-url", "bucket", "region", "AGENT_MODEL", "AGENT_THINKING"}
	for name, data := range r.secrets {
		for key, value := range data {
			if slices.Contains(public, key) {
				continue
			}
			for _, c := range result.Calls {
				if strings.Contains(c.String(), value) {
					t.Errorf("put %s/%s on a command line of %s", name, key, c.Tool)
				}
			}
		}
	}
}

func TestRecipesAreRepeatable(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]struct{ databaseHost, tls, objectStore, chat string }{
		"local": {"postgres", "disable", "http://seaweedfs:8333", "http://chat.localhost:8088"},
		"gcp":   {"10.20.0.3", "require", "https://storage.googleapis.com", "https://chat.platform.example.com"},
		"aws":   {"octogee.abc123." + awsRegion + ".rds.amazonaws.com", "require", "https://s3." + awsRegion + ".amazonaws.com", "https://chat.platform.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRecipe(t, name)
			result := r.execute(t, r.path).Succeeded(t)
			r.keepsSecretsOffCommandLines(t, result)
			settings := r.objects["ConfigMap/platform-settings"]["data"].(object)
			if settings["db-host"] != want.databaseHost || settings["db-sslmode"] != want.tls || settings["chat-url"] != want.chat {
				t.Errorf("settings %v", settings)
			}
			if name != "gcp" {
				store := r.secrets["object-store"]
				if store["endpoint-url"] != want.objectStore || store["access-key"] == "" || store["secret-key"] == "" || strings.ContainsAny(store["access-key"]+store["secret-key"], "\t\n") || name != "local" && store["secret-key"] != "stub/secret+key" {
					t.Errorf("object store %v", store)
				}
			} else if _, hasHmac := r.secrets["object-store"]; hasHmac {
				t.Errorf("gcp default should use Workload Identity instead of static HMAC object-store secret")
			}
			for _, bundled := range []string{"StatefulSet/postgres", "Deployment/seaweedfs"} {
				if _, installed := r.objects[bundled]; installed != (name == "local") {
					t.Errorf("%s installed: %t", bundled, installed)
				}
			}
			if gateway := r.secrets["gateway-environment"]; gateway["MATTERMOST_BOT_TOKEN"] != "bot token" || gateway["OPENCLAW_GATEWAY_TOKEN"] != r.secrets["platform-credentials"]["gateway-token"] {
				t.Errorf("gateway credentials %v", gateway)
			}
			if name != "local" {
				for _, line := range []string{"10.100.0.1", "chat.platform.example.com", "git.platform.example.com"} {
					if !strings.Contains(result.Stdout, line) {
						t.Errorf("does not say to point DNS at the load balancer: no %s", line)
					}
				}
				if rule, _ := r.objects["Ingress/mattermost"]["rule"].(string); !strings.HasSuffix(rule, ",tls=mattermost-tls") {
					t.Errorf("serves chat with %q", rule)
				}
			}

			held, secrets := maps.Clone(r.held), r.snapshot()
			r.execute(t, r.path).Succeeded(t)
			if !maps.Equal(r.held, held) || !reflect.DeepEqual(r.snapshot(), secrets) {
				t.Errorf("a second run changed %v to %v, or the credentials", held, r.held)
			}
		})
	}
}

func TestCloudRecipesNeedTheirSettings(t *testing.T) {
	t.Parallel()
	for name, settings := range map[string]string{"gcp": "GCP_PROJECT DOMAIN ACME_EMAIL", "aws": "AWS_REGION DOMAIN ACME_EMAIL"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRecipe(t, name)
			for _, setting := range strings.Fields(settings) {
				delete(r.env, setting)
			}
			if result := r.execute(t, r.path).Refused(t, "missing settings: "+settings); len(result.Calls) != 0 {
				t.Errorf("called %v", result.Calls)
			}
		})
	}
	newRecipe(t, "gcp").execute(t, "deploy/cloud/check.sh").Refused(t, "name the provider: gcp or aws")
	newRecipe(t, "gcp").execute(t, "deploy/cloud/check.sh", "gcp").Refused(t, "run the install first")
}

func TestCloudRecipeDatabaseIsPrivate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		key   string
		flags []string
	}{
		"gcp": {"sql instances/octogee-cloud", []string{"--no-assign-ip", "--ssl-mode=ENCRYPTED_ONLY", "--enable-point-in-time-recovery", "--deletion-protection"}},
		"aws": {"db-instance/octogee-cloud", []string{"--no-publicly-accessible", "--storage-encrypted", "--multi-az", "--backup-retention-period 7", "--deletion-protection", "--vpc-security-group-ids sg-database"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRecipe(t, name)
			r.execute(t, r.path).Succeeded(t)
			if database := (call{Args: strings.Fields(r.held[tc.key])}); !database.Has(tc.flags...) {
				t.Errorf("created the database with %s", database)
			}
		})
	}
}

func TestAWSRecipeOpensTheDatabaseToTheClusterOnTheNextRun(t *testing.T) {
	t.Parallel()
	r := newRecipe(t, "aws")
	r.fail, r.reason = "authorize-security-group-ingress", "request timed out"
	r.execute(t, r.path).Refused(t, "request timed out")
	r.fail = ""
	for _, run := range []string{"without a database", "with a database"} {
		delete(r.held, "ingress/sgr-1")
		r.execute(t, r.path).Succeeded(t)
		if rule := r.held["ingress/sgr-1"]; rule != "--group-id sg-database --protocol tcp --port 5432 --source-group sg-cluster" {
			t.Errorf("a run %s left the database admitting %q", run, rule)
		}
	}
}

func TestGCPRecipeSize(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env                    map[string]string
		location, availability string
	}{
		"default": {nil, "--region us-central1", "--availability-type=REGIONAL"},
		"small":   {map[string]string{"GCP_ZONE": "us-central1-a", "SQL_AVAILABILITY": "ZONAL"}, "--zone us-central1-a", "--availability-type=ZONAL"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRecipe(t, "gcp")
			maps.Copy(r.env, tc.env)
			result := r.execute(t, r.path).Succeeded(t)
			cluster, database := call{Args: strings.Fields(r.held["container clusters/octogee-cloud"])}, call{Args: strings.Fields(r.held["sql instances/octogee-cloud"])}
			if !cluster.Has(tc.location, "--enable-private-nodes", "--no-enable-ip-access") || !database.Has(tc.availability) {
				t.Errorf("created %s and %s", cluster, database)
			}
			for _, c := range result.Matching("container clusters") {
				if !c.Has(tc.location) {
					t.Errorf("looked elsewhere: %s", c)
				}
			}
			r.gcp.dnsDisabled = true
			r.execute(t, r.path).Succeeded(t)
		})
	}
}

func TestRecipeModel(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ env, want map[string]string }{
		"Gemini key":   {map[string]string{"GEMINI_API_KEY": modelKey}, map[string]string{"GEMINI_API_KEY": modelKey, "AGENT_MODEL": "google/gemini-3.6-flash"}},
		"two keys":     {map[string]string{"GEMINI_API_KEY": modelKey, "OPENAI_API_KEY": "second"}, map[string]string{"GEMINI_API_KEY": modelKey, "OPENAI_API_KEY": "second", "AGENT_MODEL": "openai/gpt-6-astra"}},
		"chosen model": {map[string]string{"OPENROUTER_API_KEY": modelKey, "AGENT_MODEL": "openrouter/meta/muse-ember", "AGENT_THINKING": "max"}, map[string]string{"OPENROUTER_API_KEY": modelKey, "AGENT_MODEL": "openrouter/meta/muse-ember", "AGENT_THINKING": "max"}},
		"no key":       {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRecipe(t, "local")
			delete(r.env, "OPENROUTER_API_KEY")
			maps.Copy(r.env, tc.env)
			result := r.execute(t, r.path).Succeeded(t)
			if !maps.Equal(r.secrets["platform-model-keys"], tc.want) || strings.Contains(result.Output(), modelKey) {
				t.Errorf("stored %v, want %v, and no key in the output", r.secrets["platform-model-keys"], tc.want)
			}
		})
	}
}

func TestLocalRecipeStaysOnThisMachine(t *testing.T) {
	t.Parallel()
	r := newRecipe(t, "local")
	r.execute(t, "deploy/local/check.sh").Refused(t, "run ./deploy/local/up.sh first")
	r.execute(t, r.path).Succeeded(t)
	var config struct {
		Nodes []struct{ ExtraPortMappings []object }
	}
	decode(t, r.kind.config, &config)
	want := []object{{"containerPort": 30088.0, "hostPort": 8088.0, "listenAddress": "127.0.0.1", "protocol": "TCP"}}
	if len(config.Nodes) != 1 || !reflect.DeepEqual(config.Nodes[0].ExtraPortMappings, want) {
		t.Errorf("opens %v", config.Nodes)
	}

	r.logs = "[mattermost] connected as agent\n" + strings.Repeat("a later line\n", 100_000)
	r.execute(t, "deploy/local/check.sh").Succeeded(t)
	r.logs = "starting\n"
	r.execute(t, "deploy/local/check.sh").Refused(t, "FAIL  Gateway connected to chat", "1 of the checks failed")

	r.execute(t, "deploy/local/down.sh").Succeeded(t)
	if clusters := r.names("cluster"); len(clusters) != 0 {
		t.Errorf("left %v", clusters)
	}
}
