package identity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPrelaunchFixtureMatchesClaimSchemaAndBootClaimContract(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "..", "..", "gateway", "openclaw-tarball", "qualify", "verify-retained-builder-prelaunch.mjs")
	rawBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read prelaunch fixture %s: %v", fixturePath, err)
	}
	src := string(rawBytes)

	// Extract the JSON object literal passed to writeFile(claimPath, JSON.stringify({...})).
	re := regexp.MustCompile(`(?s)writeFile\(claimPath,\s*JSON\.stringify\((\{.*?\})\)`)
	match := re.FindStringSubmatch(src)
	if len(match) != 2 {
		t.Fatalf("could not locate JSON.stringify({...}) claim payload in %s", fixturePath)
	}

	// Normalize the JS object literal into valid JSON with concrete fixture values.
	claimJSON := match[1]
	replacer := strings.NewReplacer(
		"schemaVersion:", `"schemaVersion":`,
		"gatewayId: slug", `"gatewayId": "retained-prelaunch"`,
		"ownerUid:", `"ownerUid":`,
		"builderSlug: slug", `"builderSlug": "retained-prelaunch"`,
		"leaseId:", `"leaseId":`,
		"generation:", `"generation":`,
		"claimedAt: Date.now()", `"claimedAt": 1700000000000`,
		"overlayAppliedAt:", `"overlayAppliedAt":`,
		",\n  }", "\n  }",
		",}", "}",
	)
	claimJSON = replacer.Replace(claimJSON)

	rec, err := ParseUserClaimRecord([]byte(claimJSON))
	if err != nil {
		t.Fatalf("prelaunch fixture claim failed ParseUserClaimRecord: %v\npayload:\n%s", err, claimJSON)
	}
	if rec.SchemaVersion != 1 || rec.GatewayID == "" || rec.OwnerUID == "" || rec.LeaseID == nil || *rec.LeaseID == "" || rec.Generation == nil || *rec.Generation < 1 {
		t.Fatalf("prelaunch fixture claim missing required fields: %+v", rec)
	}

	// Verify the mock broker returns a JSON start action for openclaw-boot/claim (not HTTP 204).
	claimHandlerIdx := strings.Index(src, `"/internal/fleet/openclaw-boot/claim"`)
	if claimHandlerIdx < 0 {
		t.Fatalf("prelaunch fixture missing /internal/fleet/openclaw-boot/claim mock handler")
	}
	handlerWindow := src[claimHandlerIdx:min(len(src), claimHandlerIdx+220)]
	if !strings.Contains(handlerWindow, `action: "start"`) {
		t.Fatalf("prelaunch fixture openclaw-boot/claim handler must return JSON { action: \"start\" }, got:\n%s", handlerWindow)
	}
}
