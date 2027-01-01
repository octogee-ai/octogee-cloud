package smoke

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type digests struct {
	Platform string            `json:"platform"`
	SHA      string            `json:"sha"`
	Images   map[string]string `json:"images"`
}

func digest(n string) string { return "sha256:" + strings.Repeat(n, 64) }

func published(c *cluster) digests {
	return digests{"linux/amd64", c.build, map[string]string{"octogee-gateway": digest("1"), "octogee-gateway-builder": digest("2"), "api": digest("3")}}
}

func (c *cluster) native(args ...string) scripttest.Result {
	c.Helper()
	return nodetest.Tool(c, "scripts/ops/kind-native-provisioner.mjs", scripttest.Script{Args: args, Tools: map[string]func(call) reply{
		"docker": func(build call) reply {
			for name, replacement := range map[string]string{"octogee-gateway": "4", "octogee-gateway-builder": "5"} {
				repository := "octogee-kind-registry:5000/octogee/" + name
				if build.Flag("--tag") != repository+":native-aaaaaaa" {
					continue
				}
				if !strings.HasPrefix(build.Stdin, "FROM "+repository+"@"+published(c).Images[name]+"\n") || !build.Has("--platform=linux/amd64") {
					c.Errorf("built %s from %s", build, build.Stdin)
				}
				nodetest.Write(c, build.Flag("--metadata-file"), nodetest.JSON(c, object{"containerimage.digest": digest(replacement)}), 0o600)
				return reply{}
			}
			return scripttest.Fail("unexpected: " + build.String())
		},
	}})
}

// overlaid is a cluster whose gateway images hold the locally built provisioner.
func overlaid(t *testing.T) *cluster {
	c := newCluster(t)
	c.env["OCTOGEE_EXPECT_NATIVE_PROVISIONER"] = "true"
	c.supervisor = fmt.Sprintf("%x", sha256.Sum256([]byte("candidate")))
	nodetest.Write(t, filepath.Join(c.state, "octogee-supervisor"), "candidate", 0o700)
	nodetest.Write(t, filepath.Join(c.state, "digests.json"), nodetest.JSON(t, published(c)), 0o600)
	c.native("overlay", c.state, c.state, c.build).Succeeded(t)
	return c
}

func TestTheNativeCheckProvesTheBuiltProvisionerServesBothGatewayKinds(t *testing.T) {
	t.Parallel()
	c := overlaid(t)
	images := nodetest.Decode[digests](t, nodetest.Read(t, filepath.Join(c.state, "digests.json"))).Images
	if images["octogee-gateway"] != digest("4") || images["octogee-gateway-builder"] != digest("5") || images["api"] != digest("3") {
		t.Errorf("the cluster would run %v", images)
	}
	c.smoke("kind-agent-round-trip").Succeeded(t)
	c.native("verify", c.state, "isolated").Refused(t, "Incomplete native gateway coverage")
	c.smoke(isolatedSmoke).Succeeded(t)
	c.native("verify", c.state, "isolated").Succeeded(t)
	receipts := filepath.Join(c.state, "native-mounts.jsonl")
	nodetest.Write(t, receipts, strings.ReplaceAll(nodetest.Read(t, receipts), `"kind":"shared"`, `"kind":"other"`), 0o600)
	c.native("verify", c.state, "isolated").Refused(t, "Incomplete native gateway coverage")

	unreplaced := overlaid(t)
	unreplaced.samePod = true
	unreplaced.smoke(isolatedSmoke).Succeeded(t)
	unreplaced.native("verify", unreplaced.state, "isolated").Refused(t, "Missing native executable proof after park and resume")
}

func TestTheNativeCheckRejectsAnotherProvisioner(t *testing.T) {
	t.Parallel()
	for want, broken := range map[string]func(*cluster){
		"Missing or mismatched native provisioner on shared-a":  func(c *cluster) { c.supervisor = "" },
		"Missing or mismatched native provisioner on shared-a ": func(c *cluster) { c.supervisor = strings.Repeat("0", 64) },
		"Expected one ready native shared gateway on shared-a":  func(c *cluster) { c.publishedImages = true },
	} {
		c := overlaid(t)
		broken(c)
		c.smoke("kind-agent-round-trip").Refused(t, strings.TrimSpace(want))
	}
}

func TestTheNativeOverlayNeedsBothImagesOfThisCommit(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*digests){
		"another platform":  func(d *digests) { d.Platform = "linux/arm64" },
		"another commit":    func(d *digests) { d.SHA = strings.Repeat("d", 40) },
		"no isolated image": func(d *digests) { delete(d.Images, "octogee-gateway-builder") },
	} {
		c := newCluster(t)
		recorded := published(c)
		change(&recorded)
		nodetest.Write(t, filepath.Join(c.state, "digests.json"), nodetest.JSON(t, recorded), 0o600)
		nodetest.Write(t, filepath.Join(c.state, "octogee-supervisor"), "candidate", 0o700)
		result := c.native("overlay", c.state, c.state, c.build).Refused(t, "Native Kind requires both amd64 gateway images from the selected commit")
		if len(result.Calls) > 0 {
			t.Errorf("%s: built %s", name, result.Calls)
		}
	}
}
