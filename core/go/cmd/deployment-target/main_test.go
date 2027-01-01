package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const hostedRegistry = "testdata/deployment-targets.json"

type object = map[string]any

func edited(t *testing.T, edit func(document object, prod, test object)) string {
	t.Helper()
	raw, err := os.ReadFile(hostedRegistry)
	if err != nil {
		t.Fatal(err)
	}
	var document object
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	targets := document["targets"].(object)
	edit(document, targets["prod-central"].(object), targets["test-central"].(object))
	return written(t, document)
}

func written(t *testing.T, document any) string {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func printed(t *testing.T, registry string, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := run(args, registry, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func refused(t *testing.T, registry, want string, args ...string) {
	t.Helper()
	var out strings.Builder
	if err := run(args, registry, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() != 0 {
		t.Errorf("%v: got %v and output %q, want %q", args, err, out.String(), want)
	}
}

func TestATargetIsSelectedByExactlyOneKnownName(t *testing.T) {
	for want, args := range map[string][]string{
		"Exactly one of --environment or --target is required": {},
		"Exactly one of":                             {"--environment=prod", "--target=prod-central"},
		"--environment is given twice":               {"--environment=test", "--environment=prod"},
		"--target is given twice":                    {"--target=test-central", "--target=prod-central"},
		"Unknown deployment environment: build-week": {"--environment=build-week"},
		"Unknown deployment target: prod-west":       {"--target=prod-west"},
		"Unknown argument: --west":                   {"--environment=prod", "--west"},
		"Unknown output format: dotenv":              {"--environment=test", "--format=dotenv"},
		"Unknown argument: --format=json":            {"--helm", "--target=test-central", "--format=json"},
		"Unknown argument: --check":                  {"--check", "--target=test-central"},
	} {
		refused(t, hostedRegistry, want, args...)
	}
	refused(t, hostedRegistry, "Unknown deployment environment: ", "--environment=")
	if got := printed(t, "/nonexistent", "--check"); got != "" {
		t.Errorf("--check printed %q", got)
	}
}

func TestReleaseAutomationRefusesACandidateTarget(t *testing.T) {
	registry := edited(t, func(document, _, test object) {
		test["lifecycle"] = "candidate"
		delete(document["activeTargets"].(object), "test")
	})
	refused(t, registry, "test-central is a candidate", "--target=test-central", "--reject-candidate-target")
	if !strings.Contains(printed(t, registry, "--target=test-central"), "lifecycle=candidate\n") {
		t.Error("an operator must still be able to read a candidate")
	}
	printed(t, registry, "--target=prod-central", "--reject-candidate-target")
}

func TestAHostedTargetPrintsTheValuesReleaseAutomationReads(t *testing.T) {
	lines := strings.Split(printed(t, hostedRegistry, "--environment=prod"), "\n")
	for _, want := range []string{
		"target_id=prod-central",
		"kube_context=gke_example-production_east_example-cluster",
		"artifact_registry_repository=east-docker.pkg.dev/example-production/images",
		"cloud_sql_connection_name=example-production:east:example-pg",
		"cloud_sql_mattermost_password_secret_name=CHAT_DB_PASSWORD",
		"cloud_sql_point_in_time_recovery_enabled=false",
		"cloud_sql_agent_store_database_name=example_agents_prod",
		"customer_hosting_project_id=example-prod-hosting",
		"kms_key_name=projects/example-production/locations/east/keyRings/example-creds/cryptoKeys/integrations",
		"network_policy_enforce_default_deny=false",
		"network_policy_control_plane_cidr=",
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("missing %q", want)
		}
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(printed(t, hostedRegistry, "--environment=prod", "--format=json")), &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != len(lines)-1 || fields["kube_context"] != "gke_example-production_east_example-cluster" {
		t.Errorf("JSON and line output differ: %v", fields)
	}
	refused(t, edited(t, func(_, prod, _ object) { prod["namespace"] = "example\nregion=elsewhere" }),
		"namespace contains a newline", "--environment=prod")
}

func TestOnlyExactFieldNamesAreRead(t *testing.T) {
	want := printed(t, hostedRegistry, "--environment=prod")
	// JSON writes keys in order, so each misspelled key comes after the real one.
	for name, edit := range map[string]func(document, prod, test object){
		"active targets":  func(document, _, _ object) { document["activetargets"] = object{"prod": "test-central"} },
		"a target field":  func(_, prod, _ object) { prod["clusterprojectid"] = "example" },
		"a section":       func(_, prod, _ object) { prod["cloudsql"] = object{"projectId": "example"} },
		"a section field": func(_, prod, _ object) { prod["kms"].(object)["keyring"] = "other" },
		"an unchecked network boundary": func(_, prod, _ object) {
			prod["networkboundary"] = object{"controlPlaneCidr": "0.0.0.0/0"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := printed(t, edited(t, edit), "--environment=prod"); got != want {
				t.Errorf("another spelling changed the output:\n%s", got)
			}
		})
	}
}

func TestATargetNeedsAName(t *testing.T) {
	registry := edited(t, func(document, _, test object) {
		unnamed := maps.Clone(test)
		unnamed["lifecycle"], unnamed["clusterProjectId"], unnamed["customerHostingProjectId"] = "frozen", "example-unnamed", "example-other-hosting"
		document["targets"].(object)[""] = unnamed
	})
	refused(t, registry, "has a target without a name", "--environment=nowhere")
}

func TestSchemaVersionOneIsReadInAnyNumericSpelling(t *testing.T) {
	raw, err := os.ReadFile(hostedRegistry)
	if err != nil {
		t.Fatal(err)
	}
	want := printed(t, hostedRegistry, "--environment=prod")
	for _, version := range []string{"1.0", "1e0"} {
		path := filepath.Join(t.TempDir(), "targets.json")
		text := strings.Replace(string(raw), `"schemaVersion": 1`, `"schemaVersion": `+version, 1)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := printed(t, path, "--environment=prod"); got != want {
			t.Errorf("%s: got %s", version, got)
		}
	}
}

func TestAnInstallWithoutHostedSettingsPrintsOnlyWhatItHas(t *testing.T) {
	registry := written(t, object{
		"schemaVersion": 1, "activeTargets": object{"local": "kind"},
		"targets": object{"kind": object{
			"environment": "local", "lifecycle": "active", "namespace": "factory", "clusterName": "kind", "kubeContext": "kind-factory",
			"siteOrigin": "http://localhost:4321", "appOrigin": "http://localhost:4322", "apiOrigin": "http://localhost:3001",
			"gitOrigin": "http://localhost:3000", "mattermostOrigin": "http://localhost:8065", "gatewayValuesFile": "values.yaml",
		}},
	})
	out := printed(t, registry, "--environment=local")
	if !strings.Contains(out, "kube_context=kind-factory\n") || strings.Contains(out, "project_id") || strings.Contains(out, "cloud_sql") {
		t.Errorf("got %s", out)
	}
	refused(t, registry, "Deployment target kind has no hosted deployment settings", "--helm", "--environment=local")
	printed(t, "../../deploymenttarget/deployment-targets.json", "--environment=kind")
}

func TestHelmValuesFollowTheTarget(t *testing.T) {
	out := printed(t, hostedRegistry, "--helm", "--target=test-central")
	for _, want := range []string{
		"global:\n  deploymentTargetId: \"test-central\"\n  deploymentProjectId: \"example\"\n",
		"projectRunner:\n  apiServerEgressCidrs: [\"10.0.0.87/32\",\"10.200.0.1/32\"]\ncloud-sql-proxy:\n",
		"mattermost:\n  ingress:\n    staticIpName: \"chat-ip-test\"\n",
		"    MM_URL: \"http://mattermost.example.svc.cluster.local:8065\"\n",
		"  gcpServiceAccount: \"octogee-glm-controller@example.iam.gserviceaccount.com\"\n",
		"  workloadIdentityProject: \"example\"\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	registry := edited(t, func(_, _, test object) {
		test["networkBoundary"] = object{"controlPlaneCidr": "172.20.16.16/28", "privateServicesCidr": "172.24.0.0/16"}
	})
	if !strings.Contains(printed(t, registry, "--helm", "--target=test-central"),
		"networkPolicy:\n  enforceDefaultDeny: true\n  controlPlaneCidr: \"172.20.16.16/28\"\n  privateServicesCidr: \"172.24.0.0/16\"\ncloud-sql-proxy:") {
		t.Error("the network boundary must turn on the default deny policy")
	}
}

func TestARegistryThatCouldMixUpInstallsIsRefused(t *testing.T) {
	ingress := func(target object) object { return target["ingress"].(object) }
	for want, edit := range map[string]func(document, prod, test object){
		"must be a non-empty string":    func(_, _, test object) { test["customerHostingProjectId"] = "" },
		"schemaVersion must be 1":       func(document, _, _ object) { document["schemaVersion"] = 2 },
		"lifecycle is invalid: retired": func(_, _, test object) { test["lifecycle"] = "retired" },
		"Active deployment target does not exist: gone": func(document, _, _ object) {
			document["activeTargets"].(object)["test"] = "gone"
		},
		"Active deployment target prod-central belongs to prod": func(document, _, _ object) {
			document["activeTargets"].(object)["test"] = "prod-central"
		},
		"Active deployment target test-central must be active":    func(_, _, test object) { test["lifecycle"] = "frozen" },
		"prod and test share Firebase project example-production": func(_, _, test object) { test["firebaseProjectId"] = "example-production" },
		"prod and test share cluster namespace example-production/example-production": func(_, _, test object) {
			test["clusterProjectId"], test["namespace"] = "example-production", "example-production"
		},
		"promotionSourceTargetId does not exist: gone": func(_, prod, _ object) { prod["promotionSourceTargetId"] = "gone" },
		"promotionSourceTargetId must belong to test":  func(_, prod, _ object) { prod["promotionSourceTargetId"] = "prod-central" },
		"promotionSourceTargetId is only valid for prod": func(_, _, test object) {
			test["promotionSourceTargetId"] = "prod-central"
		},
		"test-central ingress identity edge-ip is already used by prod-central.edgeStaticIpName": func(_, _, test object) {
			test["clusterProjectId"] = "example-production"
		},
		"either four distinct identities or one shared edge identity": func(_, prod, _ object) {
			ingress(prod)["giteaStaticIpName"] = ingress(prod)["edgeStaticIpName"]
		},
		"customerHostingProjectId is invalid":                      func(_, _, test object) { test["customerHostingProjectId"] = "No Project" },
		"customerHostingProjectId must be isolated":                func(_, _, test object) { test["customerHostingProjectId"] = "example-production" },
		"customerHostingProjectId is already used by prod-central": func(_, _, test object) { test["customerHostingProjectId"] = "example-prod-hosting" },
		"cloudSql.pointInTimeRecoveryEnabled must be a boolean": func(_, _, test object) {
			test["cloudSql"].(object)["pointInTimeRecoveryEnabled"] = "yes"
		},
		"kms.keyRing must be a non-empty string":      func(_, _, test object) { delete(test["kms"].(object), "keyRing") },
		"test-central.storage must be an object":      func(_, _, test object) { delete(test, "storage") },
		"networkBoundary.privateServicesCidr must be": func(_, _, test object) { test["networkBoundary"] = object{"controlPlaneCidr": "10.0.0.0/28"} },
	} {
		refused(t, edited(t, edit), want, "--environment=prod")
	}
	for _, cidrs := range []any{[]any{}, []any{"34.58.245.121/27"}, []any{"0.0.0.0/32"}, []any{"300.1.1.1/32"}, []any{"::1/128"}, []any{"10.0.0.2/32", "10.0.0.2/32"}, "10.0.0.2/32"} {
		refused(t, edited(t, func(_, _, test object) { test["projectRunnerApiServerEgressCidrs"] = cidrs }),
			"must contain unique canonical IPv4 /32 CIDRs", "--environment=prod")
	}
	shared := edited(t, func(_, prod, _ object) {
		for name := range ingress(prod) {
			ingress(prod)[name] = "one-ip"
		}
	})
	printed(t, shared, "--environment=prod")
	refused(t, "/nonexistent/targets.json", "not readable at /nonexistent/targets.json (set OCTOGEE_DEPLOYMENT_TARGETS", "--environment=prod")
	broken := filepath.Join(t.TempDir(), "targets.json")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, broken, "is not valid JSON", "--environment=prod")
}
