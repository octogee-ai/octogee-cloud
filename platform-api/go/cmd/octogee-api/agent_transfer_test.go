package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"

	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/internalroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

type transferBlobs struct {
	fleetbroker.BlobStore
	data    map[string][]byte
	deleted []string
}

func (b *transferBlobs) Save(_ context.Context, path string, data []byte, _ string, match string) error {
	if match == "0" && b.data[path] != nil {
		return fleetbroker.ErrBlobPreconditionFailed
	}
	b.data[path] = data
	return nil
}
func (b *transferBlobs) Download(_ context.Context, path string) (*fleetbroker.BlobObject, error) {
	if b.data[path] == nil {
		return nil, nil
	}
	return &fleetbroker.BlobObject{Bytes: b.data[path]}, nil
}
func (b *transferBlobs) SaveStream(ctx context.Context, path string, body io.Reader, _ int64, contentType string, match string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return b.Save(ctx, path, data, contentType, match)
}
func (b *transferBlobs) OpenStream(_ context.Context, path string) (io.ReadCloser, int64, error) {
	if b.data[path] == nil {
		return nil, 0, fleetbroker.ErrBlobNotFound
	}
	return io.NopCloser(bytes.NewReader(b.data[path])), int64(len(b.data[path])), nil
}
func (b *transferBlobs) DeletePrefix(_ context.Context, prefix string) error {
	b.deleted = append(b.deleted, prefix)
	for k := range b.data {
		if strings.HasPrefix(k, prefix) {
			delete(b.data, k)
		}
	}
	return nil
}

const transferUID, transferGateway, transferSlug, transferAgent = "u1", "gw1", "alice", "octogee-alice-coach"

func newTransferStore(t *testing.T) *platformstate.Store {
	t.Helper()
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set OCTOGEE_TEST_POSTGRES_DSN")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "agent-transfer")
	check(err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("transfer_fixture_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "transfer"})
	check(err)
	t.Cleanup(func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); check(err) })
	s := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	const uid, gateway, slug = transferUID, transferGateway, transferSlug
	check(s.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(s.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(s.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete", "agentId": transferAgent}}, nil))
	check(s.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": gateway, "createdAt": 1, "createdBy": "op", "updatedAt": 1, "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "standard", "ownerUid": uid, "builderSlug": slug}))
	check(s.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gateway, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 3, UpdatedAt: 3}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, uid, map[string]any{"gatewayId": gateway, "gatewayAssignedAt": 3}, nil)
	}))
	empty := map[string]any{}
	check(s.FleetRegistry.Create(ctx, map[string]any{"gatewayId": gateway, "release": 1, "lifecycle": "serving", "createdAt": 1, "runtime": "gce-vm", "vm": map[string]any{"instanceId": "123"}, "helm": empty, "heartbeat": empty, "lastError": empty}))
	check(s.Workspaces.Put(ctx, map[string]any{"slug": slug, "id": "fixture", "ownerUid": uid, "ownerActive": true}))
	for _, pid := range []string{"demo", "archived"} {
		check(s.Workspaces.ReserveProject(ctx, map[string]any{"workspaceSlug": slug, "projectSlug": pid, "ownerUid": uid, "provisioningState": "active", "archived": pid == "archived"}))
	}
	return s
}

func TestPostgresAgentTransfer(t *testing.T) {
	s := newTransferStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, gateway, slug, agent = transferUID, transferGateway, transferSlug, transferAgent
	empty := map[string]any{}
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	blobs := &transferBlobs{data: map[string][]byte{}}
	deps := brokers.AgentImportDeps{DB: s, Store: &agentImportStoreAdapter{store: s}, Blobs: blobs, Now: clock, Features: publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{publicroutes.FlagAgentImport, publicroutes.FlagAgentExport}), time.Second, nil)}
	product := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing service identity")
		}
		var payload map[string]any
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["uid"] != uid {
			t.Error("wrong owner")
		}
		switch r.URL.Path {
		case "/internal/product/model-access":
			fmt.Fprint(w, `{"modelAccess":"house_only"}`)
		case "/internal/product/model-access/agent-identity":
			switch payload["action"] {
			case "read":
				fmt.Fprint(w, `{"name":"Kit","emoji":null,"persona":null}`)
			case "sync", "replace":
				fmt.Fprint(w, `{"ok":true}`)
			default:
				t.Error(payload)
			}
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer product.Close()
	path := filepath.Join(t.TempDir(), "projected")
	check(os.WriteFile(path, []byte("fixture"), 0600))
	deps.BindProduct(&brokers.HTTPProductModelAccess{Endpoint: product.URL + "/internal/product/model-access", Client: product.Client(), TokenPath: path}, nil)
	h := brokers.NewAgentImportBrokerHandler(deps)
	bound := middleware.WithAuthUser(middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: gateway, OwnerUID: uid}), middleware.AuthUser{UID: uid, WorkspaceSlug: slug})
	call := func(method, path string, body any, code int, want string) string {
		t.Helper()
		data, err := json.Marshal(body)
		check(err)
		r := httptest.NewRequest(method, path, strings.NewReader(string(data))).WithContext(bound)
		r.Header.Set("Content-Type", "application/json")
		if strings.Contains(path, "/blobs/") {
			r.Header.Set("x-agent-import-mime", "image/png")
		}
		if strings.Contains(path, "/snapshots/") || strings.Contains(path, "/blobs/") {
			r.Header.Set("Content-Type", "application/octet-stream")
		}
		w := httptest.NewRecorder()
		var deadline time.Time
		h.ServeHTTP(deadlineResponse{w, &deadline, &deadline}, r)
		if w.Code != code || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%s %s: want %d %s got %d %s", method, path, code, want, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, intent := range []string{"source_listing", "preview", "apply", "status", "rollback", "abandon"} {
		call("POST", "/authorize", map[string]any{"gatewayId": gateway, "intent": intent}, 200, `"preserveConvergedContextFiles":true`)
	}
	call("POST", "/authorize", map[string]any{"gatewayId": gateway, "intent": "recovery"}, 403, "forbidden")
	deps.Features = publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider(nil), time.Second, nil)
	enabled := h
	h = brokers.NewAgentImportBrokerHandler(deps)
	for _, intent := range []string{"source_listing", "preview", "apply"} {
		call("POST", "/authorize", map[string]any{"gatewayId": gateway, "intent": intent}, 404, "feature_unavailable")
	}
	for _, intent := range []string{"status", "rollback", "abandon"} {
		call("POST", "/authorize", map[string]any{"gatewayId": gateway, "intent": intent}, 200, `"preserveConvergedContextFiles":true`)
	}
	h = enabled
	// A restored workspace accepts only direct or content-addressed manifest objects.
	for _, invalid := range []string{"a/.secret", "images//poster", "runtime-state/a", "%00", "a%5Cb", "images/constructor", "/abs", "a/../bad", strings.Repeat("a", 1025)} {
		call("PUT", "/blobs/imp?path="+invalid, "demo", 400, "invalid_import_blob")
	}
	data, _ := json.Marshal("demo")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	key := "customers/alice/.objects/" + digest
	for _, id := range []string{"imp", "applied"} {
		response := call("PUT", "/blobs/"+id+"?path=images/demo.png", "demo", 201, key)
		var got map[string]any
		check(json.Unmarshal([]byte(response), &got))
		if got["sha256"] != digest || got["mimeType"] != "image/png" || got["type"] != "blob" || got["size"] != float64(len(data)) {
			t.Fatal(got)
		}
	}
	if len(blobs.data) != 1 {
		t.Fatal("duplicate or invalid uploads saved")
	}
	blobs.data[key] = []byte("mismatch")
	call("PUT", "/blobs/imp?path=images/demo.png", "demo", 503, "blob_save_failed")
	blobs.data[key] = data
	call("DELETE", "/blobs/imp", nil, 204, "")
	if string(blobs.data[key]) != string(data) {
		t.Fatal("abandon removed shared content")
	}
	blobs.deleted = nil
	call("GET", "/identity", nil, 200, "Kit")
	call("PATCH", "/identity", map[string]any{"persona": "new"}, 204, "")
	call("PUT", "/identity", map[string]any{"name": "Kit", "persona": nil, "emoji": nil}, 204, "")
	entry := map[string]any{"uid": uid, "slug": slug, "id": "imp", "createdAt": now.Format(time.RFC3339), "updatedAt": now.Format(time.RFC3339), "status": "previewed"}
	call("PUT", "/records/imp", entry, 204, "")
	call("GET", "/records/latest", nil, 200, "null")
	entry["status"] = "failed"
	call("PUT", "/records/imp", entry, 204, "")
	call("GET", "/records/latest", nil, 200, "failed")
	entry["status"] = "abandoned"
	call("POST", "/records/imp/abandon", entry, 200, "abandoned")
	call("GET", "/records/latest", nil, 200, "null")
	entry["id"], entry["status"], entry["importCommit"] = "applied", "complete", strings.Repeat("a", 40)
	call("PUT", "/records/applied", entry, 204, "")
	entry["status"] = "abandoned"
	call("POST", "/records/applied/abandon", entry, 409, "invalid_import_state")
	agents := call("GET", "/exports/agents", nil, 200, "octogee-alice-proj-demo-coach")
	if strings.Contains(agents, "archived") || !strings.Contains(agents, "Kit") {
		t.Error(agents)
	}
	call("POST", "/exports/authorize", map[string]any{"agentId": "octogee-alice-proj-archived-coach"}, 409, "export_not_available")
	raw := call("POST", "/exports/authorize", map[string]any{"agentId": agent}, 200, `"epoch":1`)
	var source map[string]any
	check(json.Unmarshal([]byte(raw), &source))
	export := map[string]any{"id": "export-demo", "kind": "authored-agent-export", "uid": uid, "slug": slug, "gatewayId": gateway, "source": source, "destination": map[string]any{"owner": "org", "repo": "sandbox"}, "changes": []any{}, "sourceDigest": "fixture", "assetIdentity": "fixture", "createdAt": now.Format(time.RFC3339)}
	b, err := json.Marshal(export)
	check(err)
	export["approvalHash"] = fmt.Sprintf("%x", sha256.Sum256(b))
	export["updatedAt"], export["status"] = export["createdAt"], "previewed"
	const ep = "/exports/records/export-demo"
	const snap = "/exports/snapshots/export-demo"
	call("PUT", snap, empty, 409, "export_not_available")
	call("PUT", ep, export, 204, "")
	call("PUT", snap, empty, 204, "")
	call("PUT", snap, empty, 409, "export_not_available")
	call("GET", snap, nil, 200, "{}")
	call("GET", "/exports/records/latest", nil, 200, "previewed")
	export["expectedCommit"], export["status"] = strings.Repeat("b", 40), "complete"
	call("PUT", ep, export, 409, "export_not_available")
	export["status"] = "publishing"
	check(s.Gateways.PatchAssignment(ctx, gateway, uid, map[string]any{"epoch": 2}, nil))
	call("PUT", ep, export, 409, "export_not_available")
	check(s.Gateways.PatchAssignment(ctx, gateway, uid, map[string]any{"epoch": 1}, nil))
	call("PUT", ep, export, 204, "")
	export["status"], export["commitUrl"] = "complete", "untrusted"
	call("PUT", ep, export, 204, "")
	call("GET", ep, nil, 200, "https://github.com/org/sandbox/commit/b")
	reap := http.NewServeMux()
	mountImportReaper(reap, internalroutes.AgentImportReaperDeps{Store: &reaperStoreAdapter{store: s}, Blobs: blobs, Now: clock, BearerToken: "fixture"})
	clean := func(path string, n int) {
		t.Helper()
		r := httptest.NewRequest("POST", path, nil)
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		reap.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprintf(`"cleaned":%d`, n)) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	now = now.Add(26 * time.Hour)
	clean("/api/agent-import-reaper", 2)
	if !slices.Equal(blobs.deleted, []string{"agent-imports/u1/imp/", "customers/alice/agent-imports/imp/", "agent-imports/u1/export-demo/"}) {
		t.Fatal(blobs.deleted)
	}
	call("GET", "/exports/records/latest", nil, 200, "null")
	call("GET", "/records/latest", nil, 200, "complete")
	now = now.Add(8 * 24 * time.Hour)
	clean("/api/agent-import-reaper/", 1)
	if string(blobs.data[key]) != string(data) {
		t.Fatal("expiry removed shared content")
	}
	if len(blobs.deleted) != 4 || blobs.deleted[3] != "agent-imports/u1/applied/" {
		t.Fatal(blobs.deleted)
	}
}
