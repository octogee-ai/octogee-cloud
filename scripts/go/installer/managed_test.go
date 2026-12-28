package installer

import (
	"encoding/base64"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	published = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	amd64     = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	index     = `{"manifests":[{"digest":"sha256:2222222222222222222222222222222222222222222222222222222222222222","platform":{"os":"linux","architecture":"arm64"}},{"digest":"` + amd64 + `","platform":{"os":"linux","architecture":"amd64"}}]}`
	modelKey  = "example model key"
	ebsDriver = "ebs.csi.aws.com"
	pdDriver  = "pd.csi.storage.gke.io"
)

// installation is one installer with the account and cluster that it works on.
type installation struct {
	*provider
	*cluster
	script, state string
	up            []string // the arguments of up
	env           map[string]string
	tools         tools
}

func newInstallation(t *testing.T, script, context string, env map[string]string, account, disk, location, handle, driver string, usedBy map[string][]string) *installation {
	root := t.TempDir()
	state := filepath.Join(root, account)
	i := &installation{script: script, state: state, up: []string{"--sha=" + published}, env: env, cluster: newCluster(filepath.Join(state, "kubeconfig"), context), provider: &provider{held: map[string]string{}, usedBy: usedBy}}
	i.claim = func() { i.mount(disk, location, handle, volume{policy: "Delete", driver: driver, maker: driver}) }
	i.env["OPENROUTER_API_KEY"] = modelKey
	i.env["OCTOGEE_"+strings.ToUpper(script)+"_STATE"] = root
	i.tools = tools{"kubectl": i.kubectl(t), "helm": i.helm(t), "sleep": func(call) reply { return reply{} }, "docker": func(call) reply { return scripttest.Out(index) }}
	return i
}

func (i *installation) mount(disk, location, handle string, v volume) {
	v.release = func() { delete(i.held, disk) }
	i.held[disk], i.volumes[handle] = location, v
}

func newEKS(t *testing.T) (*installation, *amazon) {
	i := newInstallation(t, "eks", "eks_"+awsRegion+"_octogee", map[string]string{"AWS_REGION": awsRegion}, awsAccount+"-"+awsRegion, "volume/vol-1", "", "vol-1", ebsDriver, map[string][]string{
		"volume":          {"cluster"},
		"db-subnet-group": {"db-instance"}, "security-group": {"db-instance"}, "cluster": {"db-instance", "db-subnet-group", "security-group"},
		"launch-template": {"nodegroup"}, "user": {"access-key", "user-policy"}})
	account := &amazon{provider: i.provider, cluster: i.cluster, quota: "32.0"}
	i.tools["aws"], i.tools["eksctl"] = account.aws(t), account.eksctl(t)
	return i, account
}

func newGKE(t *testing.T) (*installation, *google) {
	i := newInstallation(t, "gke", "gke_"+gcpProject+"_us-central1-a_octogee", map[string]string{"GCP_PROJECT": gcpProject}, gcpProject, "compute disks/disk-1", "us-central1-a", "projects/"+gcpProject+"/zones/us-central1-a/disks/disk-1", pdDriver, map[string][]string{
		"compute disks":    {"container clusters"},
		"compute networks": {"container clusters", "sql instances", "compute networks peerings", "compute addresses", "compute routers"}, "iam service-accounts": {"storage hmac"}})
	account := &google{provider: i.provider, cluster: i.cluster}
	i.tools["gcloud"], i.tools["gke-gcloud-auth-plugin"] = account.gcloud(t), func(call) reply { return reply{} }
	return i, account
}

func (i *installation) run(t *testing.T, command string) scripttest.Result {
	t.Helper()
	args := []string{command}
	if command == "up" {
		args = append(args, i.up...)
	}
	return scripttest.Script{Path: "scripts/ops/" + i.script + "-install.sh", Args: args, Env: i.env, Tools: i.tools}.Run(t)
}

func onBoth(t *testing.T, test func(*testing.T, *installation)) {
	t.Parallel()
	t.Run("eks", func(t *testing.T) { t.Parallel(); i, _ := newEKS(t); test(t, i) })
	t.Run("gke", func(t *testing.T) { t.Parallel(); i, _ := newGKE(t); test(t, i) })
}

func onEach(t *testing.T, test func(*testing.T, *installation)) {
	onBoth(t, test)
	t.Run("kind", func(t *testing.T) { t.Parallel(); i, _ := newKind(t); test(t, i) })
}

func TestInstallationIsRepeatableAndRemovable(t *testing.T) {
	onEach(t, func(t *testing.T, i *installation) {
		result := i.run(t, "up").Succeeded(t)
		for _, c := range result.Calls {
			if strings.Contains(c.String(), modelKey) {
				t.Errorf("put the model key on a command line: %s", c)
			}
		}
		if strings.Contains(result.Output(), modelKey) || i.secrets["octogee-openrouter"]["api_key"] != modelKey || i.secrets["octogee-openai"] != nil || i.secrets["octogee-anthropic"] != nil {
			t.Error("wants only the exported model key, stored and not printed")
		}
		if i.secrets["mattermost-gateway"]["admin_token"] != "chat token" || i.secrets["gitea-token"]["token"] != i.gitToken {
			t.Errorf("stored tokens %v and %v", i.secrets["mattermost-gateway"], i.secrets["gitea-token"])
		}
		private(t, i.state)

		if project, _ := i.value("glm-controller", "gatewayValues", "gatewayEdge", "env", "GCP_PROJECT_ID").(string); project == "" {
			t.Error("gateway-edge does not start without GCP_PROJECT_ID")
		}

		held, secrets := maps.Clone(i.held), i.snapshot()
		delete(i.env, "OPENROUTER_API_KEY")
		i.run(t, "up").Succeeded(t)
		if !reflect.DeepEqual(i.held, held) {
			t.Errorf("a second run left %v, want %v", i.held, held)
		}
		if !reflect.DeepEqual(i.snapshot(), secrets) {
			t.Error("a second run changed the credentials")
		}

		i.heldVolumes = 2
		result = i.run(t, "down").Succeeded(t)
		if len(i.held) != 0 {
			t.Errorf("left %v", i.held)
		}
		if _, err := os.Stat(i.state); !os.IsNotExist(err) {
			t.Errorf("kept the local state: %v", err)
		}
		if i.script == "eks" && i.heldVolumes != 0 {
			t.Error("did not wait for the persistent volumes")
		}
		i.run(t, "down").Succeeded(t)
	})
}

func TestManagedInstallationUsesThePublishedImagesAndObjectStore(t *testing.T) {
	onBoth(t, func(t *testing.T, i *installation) {
		i.run(t, "up").Succeeded(t)
		if store := i.secrets["blob-store-s3"]; !strings.HasSuffix(store["access-key-id"], "STUBACCESS") || strings.TrimSpace(store["access-key-id"]) != store["access-key-id"] || store["secret-access-key"] != "stub/secret+key" {
			t.Errorf("stored the object store key as %q", store)
		}
		repository := "ghcr.io/octogee-ai/octogee-cloud/"
		if got, want := i.value("octogee-api", "image"), (object{"repository": repository + "octogee-api", "tag": published[:7], "digest": amd64}); !reflect.DeepEqual(got, want) {
			t.Errorf("runs %v, want %v", got, want)
		}
		if got := i.value("glm-controller", "platformRelease", "builderImageTag"); got != published[:7]+"@"+amd64 {
			t.Errorf("builds gateways from %v", got)
		}
	})
}

func private(t *testing.T, state string) {
	t.Helper()
	if info, err := os.Stat(state); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the local state is open to others: %v %v", info, err)
	}
	_ = filepath.WalkDir(filepath.Join(state, "secrets"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			t.Error(err)
			return nil
		}
		if info, err := entry.Info(); err != nil || !entry.IsDir() && !strings.HasSuffix(path, ".pub") && info.Mode().Perm() != 0o600 {
			t.Errorf("%s is readable by others: %v %v", path, info.Mode(), err)
		}
		return nil
	})
}

func TestAgentModelsFollowTheStoredKey(t *testing.T) {
	raw, err := os.ReadFile(scripttest.Path("core/go/modelcatalog/catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog []struct{ Ref, Provider string }
	decode(t, string(raw), &catalog)
	owners := map[string]string{}
	for _, entry := range catalog {
		owners[entry.Ref] = entry.Provider
	}
	onEach(t, func(t *testing.T, i *installation) {
		for _, tc := range []struct{ stored, want string }{{"openrouter openai anthropic", "openrouter"}, {"openai anthropic", "anthropic"}, {"openai", "openai"}} {
			delete(i.env, "OPENROUTER_API_KEY")
			for _, name := range []string{"openrouter", "openai", "anthropic"} {
				delete(i.secrets, "octogee-"+name)
				delete(i.env, strings.ToUpper(name)+"_API_KEY")
			}
			for _, name := range strings.Fields(tc.stored) {
				i.env[strings.ToUpper(name)+"_API_KEY"] = modelKey
			}
			i.run(t, "up").Succeeded(t)
			primary, fallback := i.models["builderAgentModelRef"], i.models["builderAgentFallbackModelRef"]
			for _, ref := range []string{primary, fallback, i.models["freeTierModelRef"]} {
				if owners[ref] != tc.want {
					t.Errorf("with keys for %s, uses %q of %q", tc.stored, ref, owners[ref])
				}
			}
			if primary == fallback {
				t.Errorf("falls back from %s to itself", primary)
			}
		}
		chosen := maps.Clone(i.models)
		i.modelOwner, i.env["OPENROUTER_API_KEY"] = "an-operator", modelKey
		result := i.run(t, "up").Succeeded(t)
		if !maps.Equal(i.models, chosen) || !strings.Contains(result.Stdout, "Keeping the agent models that an-operator set") {
			t.Errorf("replaced an operator's models with %v", i.models)
		}
	})
}

func TestInstallationStopsBeforeItCreatesAnything(t *testing.T) {
	for name, tc := range map[string]struct {
		only, reason string
		arrange      func(*installation)
	}{
		"no published images": {reason: "Commit " + published + " has no published images", arrange: func(i *installation) {
			i.tools["docker"] = func(c call) reply { return scripttest.Fail("ERROR: " + c.Args[3] + ": not found") }
		}},
		"no model key": {reason: "agents need a model provider key", arrange: func(i *installation) { delete(i.env, "OPENROUTER_API_KEY") }},
		"quota too small": {only: "eks", reason: "The nodes need 40 vCPUs of standard instances, and this account may run 32 in us-west-2.",
			arrange: func(i *installation) { i.env["GATEWAY_INSTANCE_TYPE"], i.env["GATEWAY_NODES"] = "m6i.2xlarge", "4" }},
		"ARM gateway nodes": {only: "eks", reason: "m7g.xlarge is not an x86_64 instance type", arrange: func(i *installation) { i.env["GATEWAY_INSTANCE_TYPE"] = "m7g.xlarge" }},
		"ARM system nodes":  {only: "eks", reason: "m7g.xlarge is not an x86_64 instance type", arrange: func(i *installation) { i.env["INSTANCE_TYPE"] = "m7g.xlarge" }},
		"no gateway nodes":  {only: "eks", reason: "GATEWAY_NODES must be a whole number", arrange: func(i *installation) { i.env["GATEWAY_NODES"] = "0" }},
		"unknown tier":      {only: "eks", reason: "SHARED_GATEWAY_TIER must be s, m or l", arrange: func(i *installation) { i.env["SHARED_GATEWAY_TIER"] = "xl" }},
		"signed out": {only: "eks", reason: "Sign in to AWS first", arrange: func(i *installation) {
			i.tools["aws"] = func(call) reply { return scripttest.Fail("ExpiredToken") }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, i *installation) {
				if tc.only != "" && tc.only != i.script {
					return
				}
				tc.arrange(i)
				i.run(t, "up").Refused(t, tc.reason)
				if len(i.held) != 0 || len(i.objects) != 0 {
					t.Errorf("created %v and %v", i.held, i.objects)
				}
			})
		})
	}
}

// The local state holds the only copy of the database password.
func TestStoppedRemovalSaysWhatIsLeftAndCanContinue(t *testing.T) {
	for name, tc := range map[string]struct{ eks, gke, reason, left string }{
		"database lookup fails":  {"rds describe-db-instances", "sql instances list", "request timed out", "database: could not be checked"},
		"cluster lookup fails":   {"eks list-clusters", "container clusters list", "request timed out", "cluster: could not be checked"},
		"bucket lookup fails":    {"s3api list-buckets", "storage buckets list", "request timed out", "assets-bucket: could not be checked"},
		"every lookup fails":     {"--region", "--project", "credentials have expired", "database: could not be checked"},
		"database not deleted":   {"rds delete-db-instance", "sql instances delete", "deletion refused", "database: octogee"},
		"cluster not deleted":    {"delete cluster", "container clusters delete", "deletion refused", "cluster: octogee"},
		"disk not deleted":       {"ec2 delete-volume", "compute disks delete", "deletion refused", "disk-1"},
		"last step not finished": {"iam delete-user --", "compute networks delete", "deletion refused", ": octogee"},
	} {
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, i *installation) {
				i.run(t, "up").Succeeded(t)
				left := tc.left
				i.stuck, i.fail, i.reason = true, tc.gke, tc.reason
				if i.script == "eks" {
					i.fail, left = tc.eks, strings.Replace(left, "disk-1", "vol-1: vol-1", 1)
				}
				i.run(t, "down").Refused(t, tc.reason, left, "run down again: that is safe")
				finishes(t, i)
			})
		})
	}
}

func finishes(t *testing.T, i *installation) {
	t.Helper()
	if len(i.held) == 0 {
		t.Error("nothing is left to delete")
	}
	if password, err := os.ReadFile(filepath.Join(i.state, "secrets", "postgres-password")); err != nil || len(password) == 0 {
		t.Errorf("lost the database password: %v", err)
	}
	i.fail, i.idle = "", ""
	i.run(t, "down").Succeeded(t)
	if _, err := os.Stat(i.state); len(i.held) != 0 || !os.IsNotExist(err) {
		t.Errorf("left %v and the state (%v)", i.held, err)
	}
}

func TestRemovalIsConfirmedBeforeTheLocalStateGoes(t *testing.T) {
	onBoth(t, func(t *testing.T, i *installation) {
		i.run(t, "up").Succeeded(t)
		i.idle = "db-instance"
		if i.script == "gke" {
			i.idle = "storage buckets"
		}
		i.run(t, "down").Refused(t, "Left:", ": ", "run down again: that is safe")
		finishes(t, i)
	})
}

func TestRemovalDeletesOnlyDisksOfItsOwnDriver(t *testing.T) {
	onBoth(t, func(t *testing.T, i *installation) {
		i.run(t, "up").Succeeded(t)
		kind, prefix, zone, driver := "volume/", "", "", ebsDriver
		if i.script == "gke" {
			kind, prefix, zone, driver = "compute disks/", "projects/"+gcpProject+"/zones/us-central1-f/disks/", "us-central1-f", pdDriver
			i.mount(kind+"vol-zonal", zone, prefix+"vol-zonal", volume{policy: "Delete", driver: driver, maker: driver})
			i.mount(kind+"vol-regional", "us-central1", "projects/"+gcpProject+"/regions/us-central1/disks/vol-regional", volume{policy: "Delete", driver: driver, maker: driver})
		}
		i.mount(kind+"vol-retained", zone, prefix+"vol-retained", volume{policy: "Retain", driver: driver, maker: driver})
		i.mount(kind+"vol-existing", zone, prefix+"vol-existing", volume{policy: "Delete", driver: driver})
		i.mount("files/share", "", "share::files", volume{policy: "Delete", driver: "files.example", maker: "files.example"})
		i.mount(kind+"vol-changed", zone, prefix+"vol-changed", volume{policy: "Delete", driver: driver, maker: driver})

		i.stuck, i.fail, i.reason = true, "delete cluster", "deletion refused"
		if i.script == "gke" {
			i.fail = "container clusters delete"
		}
		i.run(t, "down").Refused(t, "deletion refused", "vol-changed")
		changed := i.volumes[prefix+"vol-changed"]
		changed.policy = "Retain"
		i.volumes[prefix+"vol-changed"] = changed
		recorded, err := os.OpenFile(filepath.Join(i.state, "disks"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = recorded.WriteString("share::old\n")
		_ = recorded.Close()

		i.fail = ""
		result := i.run(t, "down").Succeeded(t)
		want := []string{"files/share", kind + "vol-changed", kind + "vol-existing", kind + "vol-retained"}
		if left := slices.Sorted(maps.Keys(i.held)); !slices.Equal(left, slices.Sorted(slices.Values(want))) {
			t.Errorf("left %v, want %v", left, want)
		}
		for _, handle := range []string{"share::files", prefix + "vol-changed", prefix + "vol-existing", prefix + "vol-retained"} {
			if !strings.Contains(result.Stdout, "  "+handle+"\n") {
				t.Errorf("does not name %s, which it kept", handle)
			}
		}
	})
}

func TestRemovalWhenTheClusterDoesNotAnswer(t *testing.T) {
	onBoth(t, func(t *testing.T, i *installation) {
		i.run(t, "up").Succeeded(t)
		i.unreachable = true
		i.run(t, "down").Refused(t, "Unable to connect to the server", "delete the cluster")
		for _, key := range []string{"cluster/octogee", "nodegroup/system", "nodegroup/gateways", "container clusters/octogee", "container node-pools/gateways", "volume/vol-1", "compute disks/disk-1"} {
			delete(i.held, key)
		}
		finishes(t, i)
	})
}

func TestRemovalContinuesAfterAPartOfTheCluster(t *testing.T) {
	t.Parallel()
	t.Run("eks network stays", func(t *testing.T) {
		t.Parallel()
		i, account := newEKS(t)
		i.run(t, "up").Succeeded(t)
		account.stackStuck = true
		result := i.run(t, "down").Refused(t, "the VPC has dependencies", "cluster-network: eksctl-octogee-cluster")
		if strings.Contains(result.Stderr, "  cluster: ") {
			t.Error("lists the cluster that is gone")
		}
		account.stackStuck = false
		finishes(t, i)
	})
	t.Run("gke zone does not answer", func(t *testing.T) {
		t.Parallel()
		i, account := newGKE(t)
		i.run(t, "up").Succeeded(t)
		account.silent = true
		i.run(t, "down").Refused(t, "did not respond", "cluster: could not be checked")
		account.silent = false
		finishes(t, i)
	})
}

func TestEKSNodesSandboxGateways(t *testing.T) {
	t.Parallel()
	i, _ := newEKS(t)
	i.run(t, "up").Succeeded(t)
	var config struct {
		Addons            []struct{ Name, ConfigurationValues string }
		ManagedNodeGroups []struct {
			Name, InstanceType      string
			Spot, PrivateNetworking bool
			LaunchTemplate          struct{ ID string }
			Labels                  map[string]string
			Taints                  []map[string]string
		}
	}
	raw, err := os.ReadFile(filepath.Join(i.state, "eksctl.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	decode(t, string(raw), &config)
	groups := config.ManagedNodeGroups
	if len(groups) != 2 || groups[0].Spot || groups[1].Spot || !groups[0].PrivateNetworking || !groups[1].PrivateNetworking || groups[1].LaunchTemplate.ID != "lt-0abc123" {
		t.Fatalf("node groups %+v", groups)
	}
	if !strings.Contains(string(raw), `'{"enableNetworkPolicy":"true"}'`) {
		t.Error("the cluster does not enforce network policies")
	}
	sandbox := i.objects["RuntimeClass/gvisor"]
	scheduling, _ := sandbox["scheduling"].(object)
	taint := groups[1].Taints[0]
	if want := []any{object{"key": taint["key"], "operator": "Equal", "value": taint["value"], "effect": "NoSchedule"}}; sandbox["handler"] != "runsc" || taint["effect"] != "NoSchedule" || !reflect.DeepEqual(scheduling["tolerations"], want) {
		t.Errorf("runtime class %v does not match the taint %v", sandbox, taint)
	}
	for key, value := range groups[1].Labels {
		if !reflect.DeepEqual(scheduling["nodeSelector"], object{key: value}) {
			t.Errorf("runtime class selects %v, want %s=%s", scheduling["nodeSelector"], key, value)
		}
	}
	if class := i.objects["StorageClass/gp3"]; !reflect.DeepEqual(class["parameters"], object{"type": "gp3", "encrypted": "true"}) {
		t.Errorf("stores volumes with %v", class["parameters"])
	}

	var template struct {
		MetadataOptions object
		UserData        string
	}
	raw, err = os.ReadFile(filepath.Join(i.state, "gateway-launch-template.json"))
	if err != nil {
		t.Fatal(err)
	}
	decode(t, string(raw), &template)
	if want := (object{"HttpEndpoint": "enabled", "HttpTokens": "required", "HttpPutResponseHopLimit": 1.0}); !reflect.DeepEqual(template.MetadataOptions, want) {
		t.Errorf("pods reach the metadata service: %v", template.MetadataOptions)
	}
	boot, err := base64.StdEncoding.DecodeString(template.UserData)
	if err != nil {
		t.Fatal(err)
	}
	_, script, _ := strings.Cut(string(boot), "#!/bin/bash\n")
	script, _, _ = strings.Cut(script, "\n--//--")
	path := filepath.Join(t.TempDir(), "boot.sh")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	scripttest.Script{Path: path, Tools: tools{
		"curl": func(c call) reply {
			if err := os.WriteFile(filepath.Join(c.Dir, "gvisor.tar.bz2"), []byte("another archive"), 0o600); err != nil {
				t.Error(err)
			}
			return reply{}
		},
		"dnf": func(call) reply { return reply{} },
		"tar": func(c call) reply {
			t.Errorf("unpacked an archive with another checksum: %s", c)
			return scripttest.Fail("stop")
		},
	}}.Run(t).Refused(t, "gvisor.tar.bz2: FAILED")
}

func TestEKSDataIsPrivate(t *testing.T) {
	t.Parallel()
	i, _ := newEKS(t)
	i.run(t, "up").Succeeded(t)
	database := call{Args: strings.Fields(i.held["db-instance/octogee"])}
	if !database.Has("--no-publicly-accessible", "--storage-encrypted", "--backup-retention-period 7", "--vpc-security-group-ids sg-database", "--engine postgres --engine-version 16") {
		t.Errorf("created the database with %s", database)
	}
	const rule = "--group-id sg-database --protocol tcp --port 5432 --source-group sg-cluster"
	if i.held["ingress/sgr-1"] != rule {
		t.Errorf("the database admits %q", i.held["ingress/sgr-1"])
	}
	if i.value("networkPolicy", "agentStorePostgresCidr") != "192.168.0.0/16" || !reflect.DeepEqual(i.value("projectRunner", "apiServerEgressCidrs"), []any{"10.100.0.1/32", "192.168.10.20/32", "192.168.30.40/32"}) {
		t.Errorf("network policies admit %v and %v", i.value("networkPolicy"), i.value("projectRunner"))
	}
	buckets := i.names("bucket")
	var policy struct {
		Statement []struct{ Action, Resource []string }
	}
	decode(t, i.held["user-policy/blob-store"], &policy)
	var resources []string
	for _, statement := range policy.Statement {
		for _, action := range statement.Action {
			if strings.Contains(action, "*") || strings.Contains(action, "DeleteBucket") || strings.Contains(action, "PutBucket") {
				t.Errorf("the object store user may %s", action)
			}
		}
		resources = append(resources, statement.Resource...)
	}
	var want []string
	for _, bucket := range buckets {
		want = append(want, "arn:aws:s3:::"+bucket, "arn:aws:s3:::"+bucket+"/*")
		if public := i.held["bucket/"+bucket]; strings.Count(public, "=true") != 4 {
			t.Errorf("%s blocks public access with %q", bucket, public)
		}
	}
	slices.Sort(resources)
	slices.Sort(want)
	if len(buckets) != 2 || !slices.Equal(resources, want) {
		t.Errorf("the object store user reaches %v, want %v", resources, want)
	}

	delete(i.held, "ingress/sgr-1")
	i.run(t, "up").Succeeded(t)
	if i.held["ingress/sgr-1"] != rule {
		t.Error("a second run did not restore the database's ingress rule")
	}
}

func TestEKSNodeGroupsOnAnExistingCluster(t *testing.T) {
	t.Parallel()
	const gateways, system, template = "nodegroup/gateways", "nodegroup/system", "launch-template/octogee-gateways"
	for name, tc := range map[string]struct {
		arrange func(*installation)
		reason  string
		check   func(*installation) bool
	}{
		"more gateway nodes": {arrange: func(i *installation) { i.env["GATEWAY_NODES"] = "3" },
			check: func(i *installation) bool { return i.held[gateways] == " 3-3" && i.held[system] == "m6i.xlarge 2-2" }},
		"another tier": {arrange: func(i *installation) { i.env["SHARED_GATEWAY_TIER"] = "s" },
			check: func(i *installation) bool {
				return i.value("glm-controller", "gatewayValues", "classDefaults", "shared") == "s"
			}},
		"first run stopped before the node groups": {arrange: func(i *installation) { delete(i.held, gateways); delete(i.held, system) },
			check: func(i *installation) bool { return i.held[gateways] == " 2-2" && i.held[system] == "m6i.xlarge 2-2" }},
		"another gateway type": {arrange: func(i *installation) { i.held[template] = "20261109.0 m6i.large" }, reason: "makes m6i.large gateway nodes with gVisor 20261109.0, not m6i.xlarge"},
		"another sandbox":      {arrange: func(i *installation) { i.held[template] = "None m6i.xlarge" }, reason: "makes m6i.xlarge gateway nodes with gVisor None"},
		"another system type":  {arrange: func(i *installation) { i.held[system] = "m6i.large 2-2" }, reason: "Node group system runs m6i.large nodes, not m6i.xlarge"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, _ := newEKS(t)
			i.run(t, "up").Succeeded(t)
			if tier := i.value("glm-controller", "gatewayValues", "classDefaults", "shared"); tier != "m" {
				t.Errorf("shared gateways start at tier %v", tier)
			}
			tc.arrange(i)
			held := maps.Clone(i.held)
			result := i.run(t, "up")
			if tc.reason == "" {
				if result.Succeeded(t); !tc.check(i) {
					t.Errorf("left %v", i.held)
				}
				return
			}
			result.Refused(t, tc.reason)
			if !maps.Equal(i.held, held) {
				t.Errorf("changed %v to %v", held, i.held)
			}
		})
	}
}

func TestEKSStopsWithoutASandboxBeforeItCreatesTheDatabase(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ kernel, reason string }{
		"pod does not start": {"", "no runtime for \"runsc\" is configured"},
		"host kernel":        {"Linux version 6.1.0", "do not sandbox gateways"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, _ := newEKS(t)
			i.kernel = tc.kernel
			i.run(t, "up").Refused(t, tc.reason)
			if databases := i.names("db-instance"); len(databases) != 0 {
				t.Errorf("created %v", databases)
			}
		})
	}
}

func TestGKEAccess(t *testing.T) {
	t.Parallel()
	i, account := newGKE(t)
	account.unready = 2
	result := i.run(t, "up").Succeeded(t)
	if !strings.Contains(result.Stdout, "is not visible to Cloud Storage yet; retrying") {
		t.Error("did not wait for the new account")
	}
	grants := map[string]string{}
	for _, bucket := range []string{"-octogee-assets", "-octogee-workspaces"} {
		for _, role := range []string{"objectAdmin", "legacyBucketReader"} {
			grants["gs://"+gcpProject+bucket+" roles/storage."+role] = "serviceAccount:octogee-blob-store@" + gcpProject + ".iam.gserviceaccount.com"
		}
	}
	for _, name := range i.names("grant") {
		if grants[name] != i.held["grant/"+name] {
			t.Errorf("granted %s to %s", name, i.held["grant/"+name])
		}
		delete(grants, name)
	}
	if len(grants) != 0 {
		t.Errorf("did not grant %v", grants)
	}
	if i.value("networkPolicy", "agentStorePostgresCidr") != "10.20.0.3/32" || !reflect.DeepEqual(i.value("projectRunner", "apiServerEgressCidrs"), []any{"192.168.10.20/32", "192.168.30.40/32"}) {
		t.Errorf("network policies admit %v and %v", i.value("networkPolicy"), i.value("projectRunner"))
	}

	account.dnsDisabled = true
	i.run(t, "up").Succeeded(t)
}

func TestGKERemovesANetworkThatCloudSQLStillUses(t *testing.T) {
	t.Parallel()
	const inUse, peering = "Producer services (e.g. CloudSQL) are still using this connection.", "compute networks peerings/servicenetworking-googleapis-com"
	for name, tc := range map[string]struct {
		connection, fail, reason string
		arrange                  func(*google)
	}{
		"own peering":              {connection: inUse},
		"own peering already gone": {connection: inUse, arrange: func(g *google) { delete(g.held, peering) }},
		"two peerings": {connection: inUse, arrange: func(g *google) {
			g.held["services vpc-peerings/second"], g.held["compute networks peerings/second"] = "", ""
		}},
		"peering cannot be removed": {connection: inUse, fail: "peerings delete servicenetworking", reason: "deletion refused"},
		"another reason":            {connection: "PERMISSION_DENIED: deleteConnection", reason: "PERMISSION_DENIED: deleteConnection"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i, account := newGKE(t)
			i.run(t, "up").Succeeded(t)
			if tc.arrange != nil {
				tc.arrange(account)
			}
			account.connection, account.fail, account.reason = tc.connection, tc.fail, "deletion refused"
			result := i.run(t, "down")
			_, err := os.Stat(i.state)
			network := len(i.names("compute networks")) != 0
			if tc.reason != "" {
				if result.Refused(t, tc.reason); err != nil || !network || len(i.names("compute networks peerings")) == 0 {
					t.Errorf("removed the state (%v) or the network, left %v", err, i.held)
				}
				return
			}
			if result.Succeeded(t); !os.IsNotExist(err) || network || len(i.names("compute networks peerings")) != 0 {
				t.Errorf("left %v and the state (%v)", i.held, err)
			}
		})
	}
}
