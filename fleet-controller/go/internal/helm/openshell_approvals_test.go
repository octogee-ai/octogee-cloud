package helm

import (
	"strings"
	"testing"
)

func TestValidateOpenShellApprovedRuleHardCeiling(t *testing.T) {
	validBase := func() OpenShellApprovedRule {
		return OpenShellApprovedRule{
			ID:           "aprv-github-1",
			Scope:        "session",
			Host:         "api.github.com",
			Port:         443,
			Protocol:     "rest",
			Methods:      []string{"get", "POST", "GET"},
			Path:         "/repos/**",
			Binaries:     []string{"/usr/local/bin/node", "/usr/bin/curl"},
			ExpiresAtMs:  1700003600000,
			ApprovedAtMs: 1700000000000,
		}
	}

	got, err := ValidateOpenShellApprovedRule(validBase())
	if err != nil {
		t.Fatalf("expected valid rule to pass, got %v", err)
	}
	if len(got.Methods) != 2 || got.Methods[0] != "GET" || got.Methods[1] != "POST" {
		t.Fatalf("expected normalized deduplicated methods, got %#v", got.Methods)
	}
	key := SanitizeOpenShellRuleKey("aprv-GitHub.1!")
	if !strings.HasPrefix(key, "approved_aprv_github_1_") || !openshellPolicyKeyRe.MatchString(key) {
		t.Fatalf("unexpected sanitized key: %q", key)
	}
	if SanitizeOpenShellRuleKey("aprv-GitHub.1!") != key {
		t.Fatal("SanitizeOpenShellRuleKey must be deterministic")
	}

	blockedHosts := []string{
		"",
		"*",
		"*.example.com",
		"localhost",
		"sub.localhost",
		"host.openshell.internal",
		"metadata",
		"metadata.goog",
		"metadata.google.internal",
		"svc.cluster.internal",
		"127.0.0.1",
		"127.0.1.1",
		"::1",
		"0.0.0.0",
		"::",
		"169.254.169.254",
		"fe80::1",
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.10",
		"100.64.0.1",
		"fd00::1",
		"224.0.0.1",
		"ff02::1",
		"::ffff:169.254.169.254",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:192.168.1.1",
	}
	for _, host := range blockedHosts {
		rule := validBase()
		rule.Host = host
		if _, err := ValidateOpenShellApprovedRule(rule); err == nil {
			t.Errorf("expected hard ceiling rejection for host %q", host)
		}
	}

	blockedBinaries := [][]string{
		{},
		{"/bin/sh"},
		{"/bin/bash"},
		{"/usr/bin/sh"},
		{"/usr/bin/bash"},
		{"/bin/dash"},
		{"/usr/bin/zsh"},
		{"/bin/busybox"},
		{"/usr/bin/env"},
		{"/usr/bin/xargs"},
		{"/usr/bin/timeout"},
		{"/usr/local/bin/sub/tool"},
		{"/opt/custom/tool"},
		{"/tmp/evil"},
		{"curl"},
		{"/usr/bin/../bin/curl"},
		{"/usr/local/bin/node with spaces"},
	}
	for _, bins := range blockedBinaries {
		rule := validBase()
		rule.Binaries = bins
		if _, err := ValidateOpenShellApprovedRule(rule); err == nil {
			t.Errorf("expected hard ceiling rejection for binaries %#v", bins)
		}
	}

	badSession := validBase()
	badSession.ExpiresAtMs = 0
	if _, err := ValidateOpenShellApprovedRule(badSession); err == nil {
		t.Error("expected session rule without expiresAtMs to be rejected")
	}

	badGateway := validBase()
	badGateway.Scope = "gateway"
	badGateway.ExpiresAtMs = 1700003600000
	if _, err := ValidateOpenShellApprovedRule(badGateway); err == nil {
		t.Error("expected gateway rule with expiresAtMs to be rejected")
	}
}

func TestNormalizeOpenShellConfigMergesAndPrunesApprovedRules(t *testing.T) {
	enabled := true
	nowMs := int64(1700000000000)
	cfg := &OpenShellConfig{
		Enabled:      &enabled,
		ApprovalMode: OpenShellApprovalModeAlwaysAllow,
		Image:        "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
		Policy: &OpenShellPolicyConfig{
			LandlockMode: OpenShellHardRequirementLandlock,
			NetworkPolicies: []OpenShellNetworkPolicy{
				{
					Key:      "npm_registry",
					Host:     "registry.npmjs.org",
					Port:     443,
					Protocol: "rest",
					Rules:    []OpenShellHTTPRule{{Method: "GET", Path: "/**"}},
					Binaries: []string{"/usr/local/bin/node"},
				},
			},
		},
		ApprovedRules: []OpenShellApprovedRule{
			{
				ID:          "expired-session",
				Scope:       "session",
				Host:        "expired.example.com",
				Port:        443,
				Methods:     []string{"GET"},
				Path:        "/**",
				Binaries:    []string{"/usr/bin/curl"},
				ExpiresAtMs: nowMs - 1,
			},
			{
				ID:          "live-session",
				Scope:       "session",
				Host:        "api.example.com",
				Port:        443,
				Methods:     []string{"GET", "POST"},
				Path:        "/v1/**",
				Binaries:    []string{"/usr/bin/curl"},
				ExpiresAtMs: nowMs + 60_000,
			},
			{
				ID:       "perm-gateway",
				Scope:    "gateway",
				Host:     "api.github.com",
				Port:     443,
				Methods:  []string{"GET"},
				Path:     "/repos/**",
				Binaries: []string{"/usr/local/bin/node"},
			},
		},
	}

	norm, err := NormalizeOpenShellConfigAt(cfg, nowMs)
	if err != nil {
		t.Fatalf("NormalizeOpenShellConfigAt failed: %v", err)
	}
	if len(norm.ApprovedRules) != 2 {
		t.Fatalf("expected 2 active approved rules, got %d: %#v", len(norm.ApprovedRules), norm.ApprovedRules)
	}
	if norm.Policy == nil || len(norm.Policy.NetworkPolicies) != 3 {
		t.Fatalf("expected 1 baseline + 2 approved network policies, got %#v", norm.Policy)
	}
	wantKeys := map[string]bool{
		SanitizeOpenShellRuleKey("live-session"): true,
		SanitizeOpenShellRuleKey("perm-gateway"): true,
	}
	if !wantKeys[norm.Policy.NetworkPolicies[1].Key] || !wantKeys[norm.Policy.NetworkPolicies[2].Key] || norm.Policy.NetworkPolicies[1].Key == norm.Policy.NetworkPolicies[2].Key {
		t.Fatalf("unexpected merged policy keys: %#v", norm.Policy.NetworkPolicies)
	}

	renorm, err := NormalizeOpenShellConfigAt(norm, nowMs)
	if err != nil {
		t.Fatalf("idempotent re-normalize failed: %v", err)
	}
	if len(renorm.Policy.NetworkPolicies) != 3 {
		t.Fatalf("expected idempotent policy count 3, got %d", len(renorm.Policy.NetworkPolicies))
	}

	badMode := *cfg
	badMode.ApprovalMode = "yolo-unchecked"
	if _, err := NormalizeOpenShellConfigAt(&badMode, nowMs); err == nil {
		t.Fatal("expected unsupported approvalMode to be rejected")
	}
}

func TestNormalizeOpenShellConfigAvoidsRuleKeyCollisionsAndRejectsConflictingIDs(t *testing.T) {
	enabled := true
	nowMs := int64(1700000000000)
	cfg := &OpenShellConfig{
		Enabled: &enabled,
		Image:   "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
		ApprovedRules: []OpenShellApprovedRule{
			{ID: "a-b", Scope: "gateway", Host: "one.example.com", Port: 443, Methods: []string{"GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
			{ID: "a_b", Scope: "gateway", Host: "two.example.com", Port: 443, Methods: []string{"GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
			{ID: "A.B", Scope: "gateway", Host: "three.example.com", Port: 443, Methods: []string{"GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
		},
	}

	norm, err := NormalizeOpenShellConfigAt(cfg, nowMs)
	if err != nil {
		t.Fatalf("NormalizeOpenShellConfigAt failed: %v", err)
	}
	if norm.Policy == nil || len(norm.Policy.NetworkPolicies) != 3 {
		t.Fatalf("expected 3 distinct approved network policies without collision, got %#v", norm.Policy)
	}
	hosts := map[string]bool{}
	keys := map[string]bool{}
	for _, np := range norm.Policy.NetworkPolicies {
		if !strings.HasPrefix(np.Key, "approved_") || !openshellPolicyKeyRe.MatchString(np.Key) {
			t.Fatalf("invalid policy key %q", np.Key)
		}
		hosts[np.Host] = true
		keys[np.Key] = true
	}
	if len(hosts) != 3 || len(keys) != 3 {
		t.Fatalf("expected 3 unique hosts and keys, got hosts=%#v keys=%#v", hosts, keys)
	}

	// Same raw ID with different spec must fail validation.
	conflict := *cfg
	conflict.ApprovedRules = []OpenShellApprovedRule{
		{ID: "dup", Scope: "gateway", Host: "one.example.com", Port: 443, Methods: []string{"GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
		{ID: "dup", Scope: "gateway", Host: "two.example.com", Port: 443, Methods: []string{"GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
	}
	if _, err := NormalizeOpenShellConfigAt(&conflict, nowMs); err == nil {
		t.Fatal("expected duplicate rule ID with different spec to be rejected")
	}

	// Same raw ID with identical spec deduplicates cleanly.
	sameDup := *cfg
	sameDup.ApprovedRules = []OpenShellApprovedRule{
		{ID: "dup", Scope: "gateway", Host: "one.example.com", Port: 443, Methods: []string{"GET", "POST"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
		{ID: "dup", Scope: "gateway", Host: "one.example.com", Port: 443, Methods: []string{"POST", "GET"}, Path: "/**", Binaries: []string{"/usr/bin/curl"}},
	}
	deduped, err := NormalizeOpenShellConfigAt(&sameDup, nowMs)
	if err != nil {
		t.Fatalf("expected identical duplicate rule to deduplicate, got %v", err)
	}
	if len(deduped.ApprovedRules) != 1 || len(deduped.Policy.NetworkPolicies) != 1 {
		t.Fatalf("expected 1 deduplicated rule/policy, got %#v", deduped.ApprovedRules)
	}
}

func TestRuntimeBundleOpenShellPolicyUpdatePreservesBootFingerprint(t *testing.T) {
	in := bundleFixture(t)
	enabled := true
	in.OpenShell = &OpenShellConfig{
		Enabled:      &enabled,
		ApprovalMode: OpenShellApprovalModeRestricted,
		Image:        "registry/octogee-openshell:v1@sha256:" + strings.Repeat("a", 64),
		Workspace:    "builder-alice",
		Policy: &OpenShellPolicyConfig{
			LandlockMode: OpenShellHardRequirementLandlock,
		},
	}
	manifest := fixtureManifest(in)
	first, err := RenderRuntimeBundle(t.Context(), in, manifest)
	if err != nil {
		t.Fatalf("first render failed: %v", err)
	}
	firstStamp := first["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]

	withRule := *in.OpenShell
	withRule.ApprovalMode = OpenShellApprovalModeAlwaysAllow
	withRule.ApprovedRules = []OpenShellApprovedRule{
		{
			ID:       "rule-1",
			Scope:    "gateway",
			Host:     "api.github.com",
			Port:     443,
			Protocol: "rest",
			Methods:  []string{"GET"},
			Path:     "/**",
			Binaries: []string{"/usr/local/bin/node"},
		},
	}
	in2 := in
	in2.OpenShell = &withRule
	in2.Previous = first
	in2.Serving = true
	in2.RenderedAt++
	second, err := RenderRuntimeBundle(t.Context(), in2, manifest)
	if err != nil {
		t.Fatalf("second render failed: %v", err)
	}
	secondStamp := second["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]
	if secondStamp != firstStamp {
		t.Fatalf("adding approved rule must NOT change bootFingerprintEnv: %v != %v", secondStamp, firstStamp)
	}
	if second["version"] == first["version"] {
		t.Fatal("adding approved rule must advance bundle version")
	}

	// Changing Landlock/filesystem paths MUST change bootFingerprintEnv because Landlock cannot hot-reload on live sandboxes.
	withFilesystemChange := withRule
	withFilesystemChange.Policy = &OpenShellPolicyConfig{
		LandlockMode:   OpenShellHardRequirementLandlock,
		ReadWritePaths: []string{"/sandbox/workspace"},
	}
	in3 := in2
	in3.OpenShell = &withFilesystemChange
	in3.Previous = second
	in3.RenderedAt++
	third, err := RenderRuntimeBundle(t.Context(), in3, manifest)
	if err != nil {
		t.Fatalf("third render failed: %v", err)
	}
	thirdStamp := third["containers"].([]any)[0].(map[string]any)["env"].(map[string]any)[bootFingerprintEnv]
	if thirdStamp == secondStamp {
		t.Fatal("changing Landlock readWritePaths must update bootFingerprintEnv")
	}
}
