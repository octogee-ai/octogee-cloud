package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestReportedVersionMatchesTagAndImage(t *testing.T) {
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	imageA := "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-builder:9068d17-oc2026.12.14@" + digestA

	cases := []struct {
		name     string
		reported string
		image    string
		want     bool
	}{
		{
			name:     "exact tag and digest match",
			reported: "9068d17-oc2026.12.14@" + digestA,
			image:    imageA,
			want:     true,
		},
		{
			name:     "short tag match",
			reported: "9068d17-oc2026.12.14",
			image:    imageA,
			want:     true,
		},
		{
			name:     "re-tagged alias with identical verified digest matches",
			reported: "41b3628-oc2026.12.14@" + digestA,
			image:    imageA,
			want:     true,
		},
		{
			name:     "registry with port and re-tagged identical digest matches",
			reported: "41b3628-oc2026.12.14@" + digestA,
			image:    "localhost:5000/octogee/octogee-gateway-builder:9068d17-oc2026.12.14@" + digestA,
			want:     true,
		},
		{
			name:     "re-tagged alias with different digest rejected",
			reported: "41b3628-oc2026.12.14@" + digestB,
			image:    imageA,
			want:     false,
		},
		{
			name:     "same tag with different digest rejected",
			reported: "9068d17-oc2026.12.14@" + digestB,
			image:    imageA,
			want:     false,
		},
		{
			name:     "different unpinned tag without digest rejected",
			reported: "41b3628-oc2026.12.14",
			image:    imageA,
			want:     false,
		},
		{
			name:     "malformed digest rejected",
			reported: "41b3628-oc2026.12.14@sha256:nothex",
			image:    "reg/repo:9068d17-oc2026.12.14@sha256:nothex",
			want:     false,
		},
		{
			name:     "empty reported tag before digest rejected",
			reported: "@" + digestA,
			image:    imageA,
			want:     false,
		},
		{
			name:     "untagged digest-only image rejected",
			reported: "41b3628-oc2026.12.14@" + digestA,
			image:    "reg/repo@" + digestA,
			want:     false,
		},
		{
			name:     "unpinned tag-only image exact match",
			reported: "v1",
			image:    "reg/repo:v1",
			want:     true,
		},
		{
			name:     "unpinned tag-only image mismatch",
			reported: "v2",
			image:    "reg/repo:v1",
			want:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reportedVersionMatchesImage(tc.reported, tc.image); got != tc.want {
				t.Fatalf("reportedVersionMatchesImage(%q, %q) = %v, want %v", tc.reported, tc.image, got, tc.want)
			}
		})
	}
}

func TestValidPrelaunchAcceptsRetaggedSameDigest(t *testing.T) {
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	owner := "u-1"
	slug := "alice"
	root := platformstate.GatewayRoot{
		GatewayID:     "alice-m-1",
		GatewayClass:  "isolated",
		DesiredStatus: "running",
		OwnerUID:      &owner,
		BuilderSlug:   &slug,
		Allocation:    &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", ClaimedByUID: owner, Generation: 7},
	}
	pod := surge.SurgePod{
		Image: "reg/octogee-gateway-builder:9068d17-oc2026.12.14@" + digestA,
	}
	health := &surge.SurgePodHealth{
		Status:         "booting",
		AttemptFencing: true,
		PrelaunchState: "held",
		HeldGeneration: 7,
		Version:        "41b3628-oc2026.12.14@" + digestA,
	}
	if !validPrelaunch(root, pod, health, "") {
		t.Fatal("expected validPrelaunch to accept re-tagged alias with matching digest")
	}
	health.Version = "41b3628-oc2026.12.14@" + digestB
	if validPrelaunch(root, pod, health, "") {
		t.Fatal("expected validPrelaunch to reject re-tagged alias with different digest")
	}
}

func TestPostgresCheckMoveEndpointAcceptsRetaggedSameDigest(t *testing.T) {
	t.Parallel()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-version-match-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_ver_match_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	id := "alice-m-1"
	podUID := "octogee-gateway-alice-m-1-vm-123456"
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	reportedVersion := "41b3628-oc2026.12.14@" + digestA

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	check(err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	d := &deploymentReconciler{
		store: db,
		surge: &surge.SurgeRuntimeClient{
			PrivateKey: privPEM,
			Now:        time.Now,
			Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch req.URL.Path {
				case "/health":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"podUid":              podUID,
						"rsyncAttemptFencing": true,
						"status":              "ready",
						"startedAt":           1000,
					})
				case "/surge-ready":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"handoffReleased": true,
						"openclawUp":      true,
						"prelaunchState":  "serving",
					})
				case "/fleet-state/" + id:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"podUid":      podUID,
						"gatewayId":   id,
						"status":      "ready",
						"startedAt":   1000,
						"version":     reportedVersion,
						"customers":   []string{},
						"migratingIn": []string{},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			}),
		},
	}
	pod := surge.SurgePod{
		UID:                     podUID,
		Name:                    podUID,
		PodIP:                   "10.128.0.5",
		Ready:                   true,
		GatewayContainerRunning: true,
		Image:                   "us-central1-docker.pkg.dev/octogee/octogee/octogee-gateway-builder:9068d17-oc2026.12.14@" + digestA,
	}

	if err := d.checkMoveEndpoint(ctx, id, pod, nil, nil); err != nil {
		t.Fatalf("expected checkMoveEndpoint to accept re-tagged alias with matching digest, got: %v", err)
	}

	reportedVersion = "41b3628-oc2026.12.14@" + digestB
	if err := d.checkMoveEndpoint(ctx, id, pod, nil, nil); err == nil {
		t.Fatal("expected checkMoveEndpoint to reject mismatched digest")
	}
}
