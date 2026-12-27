package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type unreadableReleaseCluster struct{}

func (unreadableReleaseCluster) RoundTrip(req *http.Request) (*http.Response, error) {
	list := kube.K8sList[kube.K8sObject]{}
	switch {
	case strings.HasSuffix(req.URL.Path, "/secrets"):
		for _, s := range []struct{ version, status string }{{"1", "superseded"}, {"2", "deployed"}} {
			if strings.Contains(req.URL.Query().Get("labelSelector"), "status!="+s.status) {
				continue
			}
			list.Items = append(list.Items, kube.K8sObject{
				Metadata: kube.ObjectMeta{Name: "sh.helm.release.v1.octogee-gw-shared-corrupt.v" + s.version, Labels: map[string]string{"owner": "helm", "name": "octogee-gw-shared-corrupt", "status": s.status, "version": s.version}},
				Data:     map[string]any{"release": "corrupt-payload-" + s.version},
			})
		}
	case strings.HasSuffix(req.URL.Path, "/pods"):
		for _, id := range []string{"shared-corrupt", "shared-healthy"} {
			list.Items = append(list.Items, kube.K8sObject{Metadata: kube.ObjectMeta{Name: "octogee-gateway-" + id, Labels: map[string]string{"gateway-id": id}}, Status: map[string]any{"phase": "Running"}})
		}
	}
	rec := httptest.NewRecorder()
	err := json.NewEncoder(rec).Encode(list)
	return rec.Result(), err
}

func TestPostgresUnreadableHelmReleaseHoldsOnlyItsGateway(t *testing.T) {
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
	ctx := t.Context()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-helm-unreadable-test")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("go_fleet_helm_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	check(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})

	tag := "aaaaaaa-oc2026.12.13@sha256:" + strings.Repeat("1", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	for _, id := range []string{"shared-corrupt", "shared-healthy"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 1, CreatedBy: "fixture", Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}))
		check(db.FleetRegistry.Create(ctx, initialRegistry(id, 1)))
	}

	tr, err := kube.NewRoundTripperTransport("https://kubernetes.fixture", "", unreadableReleaseCluster{}, nil)
	check(err)
	cache := kube.NewFleetInformerCache(kube.NewClient("fixture", tr), time.Now)
	var helmCalls [][]string
	runner := helm.NewSubprocessRunner(helm.RunnerDeps{K8sCache: cache, RunHelm: func(_ context.Context, args []string, _ int) (helm.SubprocessResult, error) {
		helmCalls = append(helmCalls, args)
		if args[0] == "status" {
			return helm.SubprocessResult{Code: 1, Stderr: "Error: release: not found"}, nil
		}
		return helm.SubprocessResult{}, nil
	}})
	var recorded []string
	d := deploymentReconciler{store: db, runner: runner, cache: cache, namespace: "fixture", chart: "/chart", chartFP: "fingerprint", now: time.Now,
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record: func(_ context.Context, root platformstate.GatewayRoot, _ helm.UpsertInstanceOpts, _ bool) error {
			recorded = append(recorded, root.GatewayID)
			return nil
		}}
	var logs bytes.Buffer
	logger := servicelogger.New("fleet-controller", servicelogger.WithWriter(&logs), servicelogger.WithLevel(servicelogger.LevelInfo))
	metrics := adminapi.NewMetricsRegistry()
	check(d.tick(ctx, pendingReleases{}, metrics, logger))

	for _, args := range helmCalls {
		if slices.Contains(args, "octogee-gw-shared-corrupt") {
			t.Fatalf("helm ran against the gateway with an unreadable release: %v", args)
		}
	}
	if !slices.Equal(recorded, []string{"shared-healthy"}) {
		t.Fatalf("recorded deployments %v, want only the healthy gateway", recorded)
	}
	out := logs.String()
	if !strings.Contains(out, "octogee-gw-shared-corrupt") || !strings.Contains(out, "revision 2") || strings.Contains(out, "corrupt-payload") {
		t.Fatalf("unreadable release not reported by name and revision alone: %s", out)
	}
	if rendered := metrics.Render(); !strings.Contains(rendered, `glm_gateway_reconcile_failed{gateway_id="shared-corrupt"} 1`) || strings.Contains(rendered, `gateway_id="shared-healthy"} 1`) {
		t.Fatalf("failure not counted for the unreadable gateway alone:\n%s", rendered)
	}
}
