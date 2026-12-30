package charts

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/charttest"
)

var zeroGSAVMs = set{
	"global.computer.enabled":             "true",
	"global.computer.cidr":                "10.128.0.0/20",
	"global.computer.projectId":           "example-project",
	"global.computer.kubernetesApiHost":   "10.0.0.1",
	"global.computer.vmSpec.machineType":  "n2-standard-2",
	"global.computer.bridge.image.tag":    "aaaaaaa",
	"global.computer.bridge.image.digest": digest,
}

func TestUntrustedProxyCIDRsWiredFromComputerCIDR(t *testing.T) {
	t.Parallel()
	charttest.WantEnv(t, "default octogee-api", mainContainer(t, deployment(t, umbrella(), "octogee-api")), map[string]string{
		"UNTRUSTED_PROXY_CIDRS": "-",
	})
	charttest.WantEnv(t, "computer cidr without enabled VMs", mainContainer(t, deployment(t, umbrella(set{"global.computer.cidr": "10.128.0.0/20"}), "octogee-api")), map[string]string{
		"UNTRUSTED_PROXY_CIDRS": "10.128.0.0/20",
	})
	charttest.WantEnv(t, "computer cidr with enabled VMs", mainContainer(t, deployment(t, umbrella(zeroGSAVMs), "octogee-api")), map[string]string{
		"UNTRUSTED_PROXY_CIDRS": "10.128.0.0/20",
	})
	merged := umbrellaWith(`octogee-api:
  untrustedProxyCidrs: ["10.128.0.0/20", "10.129.0.0/20"]
  env:
    UNTRUSTED_PROXY_CIDRS: "10.129.0.0/20,10.130.0.0/20"
`, zeroGSAVMs)
	apiContainer := mainContainer(t, deployment(t, merged, "octogee-api"))
	charttest.WantEnv(t, "deduplicated untrusted CIDRs", apiContainer, map[string]string{
		"UNTRUSTED_PROXY_CIDRS": "10.128.0.0/20,10.129.0.0/20,10.130.0.0/20",
	})
	count := 0
	for _, entry := range charttest.List(apiContainer, "env") {
		if charttest.Text(entry, "name") == "UNTRUSTED_PROXY_CIDRS" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("UNTRUSTED_PROXY_CIDRS rendered %d times, want 1", count)
	}
}

func TestZeroGSACustomerVMBridgeOmitsTokenReviewRBACAndSAEnv(t *testing.T) {
	t.Parallel()
	for _, saValue := range []string{"", "none", " NONE "} {
		objects := umbrella(zeroGSAVMs, set{"global.computer.serviceAccountEmail": saValue}).Objects(t)
		objects.Get(t, "Deployment", "octogee-vm-bridge")
		if objects.Find("ClusterRole", "octogee-computer-tokenreviewer-"+namespace) != nil {
			t.Errorf("sa=%q rendered ClusterRole/octogee-computer-tokenreviewer-%s", saValue, namespace)
		}
		if objects.Find("ClusterRoleBinding", "octogee-computer-tokenreview-"+namespace) != nil {
			t.Errorf("sa=%q rendered ClusterRoleBinding/octogee-computer-tokenreview-%s", saValue, namespace)
		}
		charttest.WantEnv(t, "zero-GSA octogee-api", mainContainer(t, objects.Get(t, "Deployment", "octogee-api")), map[string]string{
			"GATEWAY_COMPUTER_SERVICE_ACCOUNT_EMAIL": "-",
			"GATEWAY_COMPUTER_PROJECT_ID":            "-",
		})
	}
}

func TestComputerTokenReviewRBACBooleanValidationAndGating(t *testing.T) {
	t.Parallel()
	// Boolean false via vmBridge.enableComputerTokenReviewRbac suppresses ClusterRole and ClusterRoleBinding.
	for _, render := range []charttest.Render{
		umbrella(vms, set{"vmBridge.enableComputerTokenReviewRbac": "false"}),
		umbrellaWith("vmBridge:\n  enableComputerTokenReviewRbac: false\n", vms),
		umbrella(vms, set{"global.computer.tokenReviewRbac.enabled": "false"}),
	} {
		objects := render.Objects(t)
		if objects.Find("ClusterRole", "octogee-computer-tokenreviewer-"+namespace) != nil {
			t.Error("disabled computer TokenReview RBAC still rendered ClusterRole")
		}
		if objects.Find("ClusterRoleBinding", "octogee-computer-tokenreview-"+namespace) != nil {
			t.Error("disabled computer TokenReview RBAC still rendered ClusterRoleBinding")
		}
	}

	// Non-boolean values (e.g. quoted "false") must fail closed instead of evaluating truthy in Go templates.
	umbrellaWith("vmBridge:\n  enableComputerTokenReviewRbac: \"false\"\n", vms).Refused(t,
		"vmBridge.enableComputerTokenReviewRbac must be true or false")
	umbrellaWith("vmBridge:\n  enableComputerTokenReviewRbac: 0\n", vms).Refused(t,
		"vmBridge.enableComputerTokenReviewRbac must be true or false")

	quotedSetString := umbrella(vms)
	quotedSetString.SetString = set{"vmBridge.enableComputerTokenReviewRbac": "false"}
	quotedSetString.Refused(t, "vmBridge.enableComputerTokenReviewRbac must be true or false")

	umbrellaWith("global:\n  computer:\n    tokenReviewRbac:\n      enabled: \"false\"\n", vms).Refused(t,
		"global.computer.tokenReviewRbac.enabled must be true or false")

	// Conflicting overrides fail closed.
	umbrella(vms, set{
		"vmBridge.enableComputerTokenReviewRbac":  "false",
		"global.computer.tokenReviewRbac.enabled": "true",
	}).Refused(t, "vmBridge.enableComputerTokenReviewRbac and global.computer.tokenReviewRbac.enabled must match")

	// Explicit true without a computer GSA fails closed.
	umbrella(zeroGSAVMs, set{
		"global.computer.serviceAccountEmail":    "",
		"vmBridge.enableComputerTokenReviewRbac": "true",
	}).Refused(t, "global.computer.serviceAccountEmail is required")
}
