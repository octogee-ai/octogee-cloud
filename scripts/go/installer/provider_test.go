package installer

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// provider holds the resources of one cloud account, by kind/name. It refuses to delete a resource that another one uses.
type provider struct {
	held   map[string]string
	usedBy map[string][]string
	fail   string // calls containing this fail
	reason string
	idle   string // deletions containing this report success and do nothing
}

func (p *provider) names(kind string) []string {
	var names []string
	for key := range maps.Keys(p.held) {
		if name, found := strings.CutPrefix(key, kind+"/"); found {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (p *provider) create(kind, name, value string) reply {
	if _, exists := p.held[kind+"/"+name]; exists {
		return scripttest.Fail(kind + " " + name + " already exists")
	}
	p.held[kind+"/"+name] = value
	return reply{}
}

func (p *provider) remove(kind, name string) reply {
	if p.idle == kind {
		return reply{}
	}
	for _, user := range p.usedBy[kind] {
		if names := p.names(user); len(names) != 0 {
			return scripttest.Fail(fmt.Sprintf("%s %s is in use by %s %v", kind, name, user, names))
		}
	}
	if _, exists := p.held[kind+"/"+name]; !exists {
		return scripttest.Fail(kind + " " + name + " does not exist")
	}
	delete(p.held, kind+"/"+name)
	return reply{}
}

var wanted = regexp.MustCompile(`(?:=='|^name=|^email=|,Values=)([^']+)`)

// find answers a list that is filtered by name.
func (p *provider) find(kind, filter string) reply {
	if prefix, found := strings.CutPrefix(filter, "name:"); found {
		return scripttest.Out(strings.Join(slices.DeleteFunc(p.names(kind), func(name string) bool { return !strings.HasPrefix(name, prefix) }), "\n") + "\n")
	}
	name := wanted.FindStringSubmatch(filter)[1]
	if kind == "storage buckets" {
		name = "gs://" + name
	}
	if _, exists := p.held[kind+"/"+name]; exists {
		return scripttest.Out(name + "\n")
	}
	return reply{}
}

func (p *provider) refuses(c call) bool { return p.fail != "" && strings.Contains(c.String(), p.fail) }

const (
	awsAccount = "123456789012"
	awsRegion  = "us-west-2"
)

type amazon struct {
	*provider
	*cluster
	quota      string
	stackStuck bool
}

var awsKinds = map[string]struct{ flag, missing string }{
	"launch-template": {"--launch-template-name", "InvalidLaunchTemplateName.NotFoundException"},
	"cluster":         {"--name", "ResourceNotFoundException"},
	"nodegroup":       {"--nodegroup-name", "ResourceNotFoundException"},
	"db-subnet-group": {"--db-subnet-group-name", "DBSubnetGroupNotFoundFault"},
	"db-instance":     {"--db-instance-identifier", "DBInstanceNotFound"},
	"bucket":          {"--bucket", "404"},
	"user":            {"--user-name", "NoSuchEntity"},
	"user-policy":     {"--policy-name", "NoSuchEntity"},
	"access-key":      {"--access-key-id", "NoSuchEntity"},
	"security-group":  {"--group-id", "InvalidGroup.NotFound"},
	"volume":          {"--volume-id", "InvalidVolume.NotFound"},
}

var awsLists = map[string]string{"describe-db-instances": "db-instance", "describe-db-subnet-groups": "db-subnet-group", "list-clusters": "cluster",
	"describe-stacks": "stack", "describe-launch-templates": "launch-template", "list-buckets": "bucket", "list-users": "user",
	"list-user-policies": "user-policy", "describe-volumes": "volume"}

func (a *amazon) aws(t testing.TB) func(call) reply {
	return func(c call) reply {
		words := c.Operands("--region")
		service, operation := words[0], words[1]
		if service != "sts" && c.Flag("--region") != awsRegion {
			t.Errorf("used another region: %s", c)
		}
		if a.refuses(c) {
			return scripttest.Fail(a.reason)
		}
		query := c.Flag("--query")
		if kind := awsLists[operation]; kind != "" && !strings.Contains(query, "[0]") && wanted.MatchString(cmp.Or(c.Flag("--filters"), query)) {
			return a.find(kind, cmp.Or(c.Flag("--filters"), query))
		}
		switch operation {
		case "get-caller-identity":
			return scripttest.Out(awsAccount + "\n")
		case "describe-instance-types":
			var described string
			for _, name := range c.Args[slices.Index(c.Args, "--instance-types")+1 : slices.Index(c.Args, "--query")] {
				vcpus, architecture := "4", "i386,x86_64"
				if strings.HasSuffix(name, ".2xlarge") {
					vcpus = "8"
				}
				if strings.Contains(name, "g.") {
					architecture = "arm64"
				}
				described += name + "\t" + vcpus + "\t" + architecture + "\n"
			}
			return scripttest.Out(described)
		case "get-service-quota":
			return scripttest.Out(a.quota + "\n")
		case "describe-launch-template-versions":
			_, instance, _ := strings.Cut(a.held["launch-template/octogee-gateways"], " ")
			return scripttest.Out(instance + "\n")
		case "create-launch-template":
			var template struct{ InstanceType string }
			decode(t, content(t, c, strings.TrimPrefix(c.Flag("--launch-template-data"), "file://")), &template)
			_, tag, _ := strings.Cut(c.Flag("--tag-specifications"), "Value=")
			return a.create("launch-template", c.Flag("--launch-template-name"), strings.Trim(tag, "}]")+" "+template.InstanceType)
		case "list-nodegroups":
			return scripttest.Out(strings.Join(a.names("nodegroup"), "\t") + "\n")
		case "update-kubeconfig":
			if cmp.Or(c.Flag("--alias"), "arn:aws:eks:"+awsRegion+":"+awsAccount+":cluster/"+c.Flag("--name")) != a.context {
				t.Errorf("named the context otherwise: %s", c)
			}
			if err := os.WriteFile(c.Flag("--kubeconfig"), []byte("kind: Config\n"), 0o600); err != nil {
				t.Error(err)
			}
			return reply{}
		case "describe-vpcs":
			return scripttest.Out("192.168.0.0/16\n")
		case "describe-subnets":
			return scripttest.Out("subnet-a\tsubnet-b\n")
		case "describe-security-groups":
			return scripttest.Out(strings.Join(append(a.names("security-group"), "None")[:1], "") + "\n")
		case "create-security-group":
			return reply{Stdout: "sg-database\n", Exit: a.create("security-group", "sg-database", "").Exit}
		case "describe-security-group-rules":
			return scripttest.Out(strings.Join(append(a.names("ingress"), "None")[:1], "") + "\n")
		case "authorize-security-group-ingress":
			return a.create("ingress", "sgr-1", strings.Join(c.Args[4:], " "))
		case "create-access-key":
			return reply{Stdout: "AKIASTUBACCESS\tstub/secret+key\n", Exit: a.create("access-key", "AKIASTUBACCESS", "").Exit}
		case "list-access-keys":
			return scripttest.Out(strings.Join(a.names("access-key"), "\t") + "\n")
		case "put-user-policy":
			a.held["user-policy/"+c.Flag("--policy-name")] = c.Flag("--policy-document")
			return reply{}
		case "rb":
			return a.remove("bucket", strings.TrimPrefix(words[2], "s3://"))
		case "put-public-access-block":
			a.held["bucket/"+c.Flag("--bucket")] = c.Flag("--public-access-block-configuration")
			return reply{}
		case "wait":
			return reply{}
		}
		verb, noun, _ := strings.Cut(operation, "-")
		kind := awsKinds[noun]
		if kind.flag == "" {
			noun = strings.TrimSuffix(noun, "s")
			kind = awsKinds[noun]
		}
		if kind.flag == "" {
			t.Errorf("unexpected call: %s", c)
			return scripttest.Fail("unexpected")
		}
		name := c.Flag(kind.flag)
		if name == "" {
			name = c.Flag(kind.flag + "s")
		}
		value, found := a.held[noun+"/"+name]
		switch {
		case verb == "create":
			return a.create(noun, name, strings.Join(c.Args, " "))
		case verb == "delete" && noun == "security-group":
			delete(a.held, "ingress/sgr-1")
			return a.remove(noun, name)
		case verb == "delete":
			return a.remove(noun, name)
		case !found:
			return scripttest.Fail(fmt.Sprintf("An error occurred (%s) when calling the %s operation: %s", kind.missing, operation, name))
		case strings.Contains(query, "vpcId"):
			return scripttest.Out("vpc-1\n")
		case strings.Contains(query, "clusterSecurityGroupId"):
			return scripttest.Out("sg-cluster\n")
		case strings.Contains(query, "LaunchTemplateId"):
			return scripttest.Out("lt-0abc123\n")
		case strings.Contains(query, "Tags["):
			release, _, _ := strings.Cut(value, " ")
			return scripttest.Out(release + "\n")
		case strings.Contains(query, "instanceTypes"):
			instance, _, _ := strings.Cut(value, " ")
			return scripttest.Out(instance + "\n")
		case strings.Contains(query, "Endpoint.Address"):
			return scripttest.Out("octogee.abc123." + awsRegion + ".rds.amazonaws.com\n")
		}
		return reply{}
	}
}

func (a *amazon) eksctl(t testing.TB) func(call) reply {
	return func(c call) reply {
		if a.refuses(c) {
			return scripttest.Fail(a.reason)
		}
		if c.Has("delete cluster") {
			for _, group := range a.names("nodegroup") {
				delete(a.held, "nodegroup/"+group)
			}
			if _, exists := a.held["cluster/"+c.Flag("--name")]; exists {
				if removed := a.remove("cluster", c.Flag("--name")); removed.Exit != 0 {
					return removed
				}
			}
			if a.stackStuck {
				return scripttest.Fail("the VPC has dependencies and cannot be deleted")
			}
			return a.remove("stack", "eksctl-"+c.Flag("--name")+"-cluster")
		}
		if c.Has("scale nodegroup") {
			instance, _, _ := strings.Cut(a.held["nodegroup/"+c.Flag("--name")], " ")
			a.held["nodegroup/"+c.Flag("--name")] = instance + " " + c.Flag("--nodes-min") + "-" + c.Flag("--nodes-max")
			return reply{}
		}
		var config struct {
			Metadata          struct{ Name string }
			ManagedNodeGroups []struct {
				Name, InstanceType string
				MinSize, MaxSize   int
			}
		}
		if c.Flag("-f") == "-" {
			decode(t, c.Stdin, &config)
		} else {
			decode(t, content(t, c, c.Flag("-f")), &config)
		}
		if c.Has("create cluster") {
			if created := a.create("cluster", config.Metadata.Name, ""); created.Exit != 0 {
				return created
			}
			a.held["stack/eksctl-"+config.Metadata.Name+"-cluster"] = ""
		}
		for _, group := range config.ManagedNodeGroups {
			if _, exists := a.held["nodegroup/"+group.Name]; !exists {
				a.held["nodegroup/"+group.Name] = fmt.Sprintf("%s %d-%d", group.InstanceType, group.MinSize, group.MaxSize)
			}
		}
		return reply{}
	}
}

const gcpProject = "example-install"

type google struct {
	*provider
	*cluster
	unready     int    // grants refused because the new account is not visible yet
	connection  string // why the service networking connection cannot be deleted
	dnsDisabled bool
	silent      bool // lists come back empty with a warning
}

func (g *google) gcloud(t testing.TB) func(call) reply {
	return func(c call) reply {
		if len(c.Args) >= 2 && c.Args[0] == "auth" && c.Args[1] == "print-access-token" {
			return scripttest.Out("fake-access-token\n")
		}
		if c.Flag("--project") != gcpProject {
			t.Errorf("used another project: %s", c)
		}
		if g.refuses(c) {
			return scripttest.Fail(g.reason)
		}
		words := c.Operands("--project", "--zone", "--region", "--network", "--subnetwork", "--router", "--cluster", "--machine-type", "--num-nodes",
			"--min-nodes", "--max-nodes", "--workload-pool", "--release-channel", "--sandbox", "--image-type",
			"--display-name", "--service-account", "--security-posture", "--workload-vulnerability-scanning", "--log-filter", "--range", "--database-flags", "--condition", "--member", "--role")
		if filter := c.Flag("--filter"); filter != "" {
			if g.silent {
				return reply{Stderr: "WARNING: The following zones did not respond: us-central1-a. List results may be incomplete.\n"}
			}
			if kind := strings.Join(words[:len(words)-1], " "); kind != "compute disks" {
				return g.find(kind, filter)
			}
			if name := strings.TrimPrefix(filter, "name="); g.held["compute disks/"+name] == cmp.Or(c.Flag("--zones"), c.Flag("--regions")) {
				return scripttest.Out(name + "\n")
			}
			return reply{}
		}
		at := slices.IndexFunc(words, func(word string) bool {
			return slices.Contains([]string{"describe", "create", "delete", "update", "list", "connect", "enable", "get-credentials", "set-password", "add-iam-policy-binding", "rm", "print-access-token"}, word)
		})
		if at < 0 {
			t.Errorf("unexpected call: %s", c)
			return scripttest.Fail("unexpected")
		}
		kind, verb, name := strings.Join(words[:at], " "), words[at], strings.Join(words[at+1:], " ")
		value, found := g.held[kind+"/"+name]
		format := c.Flag("--format")
		switch kind + " " + verb {
		case "compute disks delete":
			if location := cmp.Or(c.Flag("--zone"), c.Flag("--region")); location != value {
				return scripttest.Fail(name + " was not found in " + location)
			}
		case "services enable", "sql users set-password", "projects add-iam-policy-binding", "iam service-accounts add-iam-policy-binding":
			return reply{}
		case "auth print-access-token":
			return scripttest.Out("fake-access-token\n")
		case "storage hmac create":
			return reply{Stdout: "GOOG1STUBACCESS\tstub/secret+key\n", Exit: g.create(kind, "GOOG1STUBACCESS", "ACTIVE").Exit}
		case "storage hmac update":
			if c.Has("--deactivate") {
				g.held[kind+"/"+name] = "INACTIVE"
			}
			return reply{}
		case "storage hmac list", "services vpc-peerings list":
			if kind == "services vpc-peerings" && len(g.names("compute networks")) == 0 {
				return scripttest.Fail("the network was not found")
			}
			return scripttest.Out(strings.Join(g.names(kind), "\n") + "\n")
		case "storage hmac delete":
			if value == "ACTIVE" {
				return scripttest.Fail("Cannot delete keys in ACTIVE state")
			}
		case "storage rm":
			maps.DeleteFunc(g.held, func(key, _ string) bool { return strings.HasPrefix(key, "grant/"+name+" ") })
			return g.remove("storage buckets", name)
		case "storage buckets add-iam-policy-binding":
			if g.unready > 0 {
				g.unready--
				return scripttest.Fail("Service account does not exist")
			}
			g.held["grant/"+name+" "+c.Flag("--role")] = c.Flag("--member")
			return reply{}
		case "services vpc-peerings connect":
			g.held["compute networks peerings/servicenetworking-googleapis-com"] = ""
			return g.create(kind, "servicenetworking-googleapis-com", "")
		case "services vpc-peerings delete":
			if g.connection != "" {
				return scripttest.Fail(g.connection)
			}
			delete(g.held, "compute networks peerings/servicenetworking-googleapis-com")
			return g.remove(kind, "servicenetworking-googleapis-com")
		case "container clusters update":
			g.dnsDisabled = false
			return reply{}
		case "container clusters get-credentials":
			if !c.Has("--dns-endpoint") || g.dnsDisabled {
				t.Errorf("no DNS endpoint: %s", c)
			}
			if err := os.WriteFile(c.Getenv("KUBECONFIG"), []byte("kind: Config\n"), 0o600); err != nil {
				t.Error(err)
			}
			return reply{}
		case "container clusters create":
			g.dnsDisabled = !c.Has("--enable-dns-access")
		case "container clusters delete":
			delete(g.held, "container node-pools/gateways")
		case "compute routers delete":
			delete(g.held, "compute routers nats/"+name)
		}
		switch {
		case kind == "iam service-accounts" && verb == "create":
			return g.create(kind, name+"@"+gcpProject+".iam.gserviceaccount.com", "")
		case verb == "create":
			return g.create(kind, name, strings.Join(c.Args, " "))
		case verb == "delete":
			return g.remove(kind, name)
		case !found:
			return scripttest.Fail("ERROR: The resource '" + name + "' was not found")
		case strings.Contains(format, "allowExternalTraffic") && !g.dnsDisabled:
			return scripttest.Out("True\n")
		case strings.Contains(format, "peerings[]"):
			return scripttest.Out(strings.Join(g.names("compute networks peerings"), ";") + "\n")
		case strings.Contains(format, "ipAddress"):
			return scripttest.Out("10.20.0.3\n")
		case strings.Contains(format, "email"):
			return scripttest.Out(name + "\n")
		}
		return reply{}
	}
}
