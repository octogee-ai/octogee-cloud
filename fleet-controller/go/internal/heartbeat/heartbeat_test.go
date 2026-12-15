package heartbeat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func makeEd25519KeypairPEM(t *testing.T) (privPEM string, pubPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
	return privPEM, pubPEM
}

func TestEd25519SigningAndLegacyFallback(t *testing.T) {
	privPEM, pubPEM := makeEd25519KeypairPEM(t)
	b64Priv := base64.StdEncoding.EncodeToString([]byte(privPEM))
	req := FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    "/fleet-state/shared-1",
		JobID:   "req-42",
		RawBody: `{"requestId":"req-42","gatewayId":"shared-1"}`,
	}
	nowMs := int64(1700000000000)
	sig, err := SignFleetHTTPRequest(b64Priv, req, nowMs)
	if err != nil {
		t.Fatalf("SignFleetHTTPRequest failed: %v", err)
	}
	if !VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs+5000) {
		t.Fatal("expected valid HTTP v1 signature inside 60s window")
	}
	if VerifyFleetHTTPRequest(pubPEM, req, sig, nowMs+90_000) {
		t.Fatal("expected expired HTTP v1 signature outside 60s window to fail")
	}

	var seenSigs []string
	client := &FleetStateClient{
		PrivateKey:   privPEM,
		NewRequestID: func() string { return "req-42" },
		Now:          func() time.Time { return time.UnixMilli(nowMs) },
		Transport: roundTripFunc(func(httpReq *http.Request) (*http.Response, error) {
			s := httpReq.Header.Get(SignatureHeader)
			seenSigs = append(seenSigs, s)
			raw, _ := io.ReadAll(httpReq.Body)
			if VerifyFleetHTTPRequest(pubPEM, FleetHTTPRequest{Method: http.MethodPost, Path: httpReq.URL.Path, JobID: "req-42", RawBody: string(raw)}, s, nowMs) && len(seenSigs) == 1 {
				rec := httptest.NewRecorder()
				rec.WriteHeader(401)
				return rec.Result(), nil
			}
			if !VerifyFleetRequest(pubPEM, "req-42", string(raw), s) {
				rec := httptest.NewRecorder()
				rec.WriteHeader(403)
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(200)
			_, _ = rec.Write([]byte(`{"status":"ready","gatewayId":"shared-1","customers":["alice"],"podUid":"p1","privateProjectCoachWorkspace":true}`))
			return rec.Result(), nil
		}),
	}

	baseURL := (&url.URL{Scheme: "http", Host: "gw-shared-1:3003"}).String()
	okWS, err := client.ReadPrivateProjectAgentWorkspace(context.Background(), baseURL, "shared-1", "p1", "alice")
	if err != nil || okWS == nil || !*okWS {
		t.Fatalf("expected legacy fallback workspace=true, got okWS=%v err=%v", okWS, err)
	}
	if len(seenSigs) != 2 || !strings.Contains(seenSigs[0], ".") || strings.Contains(seenSigs[1], ".") {
		t.Fatalf("expected v1 then legacy signature headers, got %v", seenSigs)
	}
}

func TestEvictionRequiresConsecutiveConfirmedObservations(t *testing.T) {
	for _, pause := range []string{"assigned", "migrating-in", "active", "unknown-journal", "unknown-owner", "shared", "unreachable", "unknown-assignment", "write-failed", "missing", "booting"} {
		t.Run(pause, func(t *testing.T) {
			phase := ""
			calls := 0
			unavailable := errors.New("fixture unavailable")
			p := NewPoller(PollerDeps{
				ListGatewayIDs: func(context.Context) ([]string, error) {
					if phase == "missing" {
						return nil, nil
					}
					return []string{"gw"}, nil
				},
				FetchFleetState: func(context.Context, string) (*GatewayFleetState, error) {
					if phase == "unreachable" {
						return nil, unavailable
					}
					s := &GatewayFleetState{Status: "ready", Users: []string{"sam"}}
					if phase == "migrating-in" {
						s.MigratingIn = []string{"sam"}
					}
					if phase == "booting" {
						s.Status = "booting"
					}
					return s, nil
				},
				ReadAssignedSlugs: func(context.Context, []string) (map[string][]string, error) {
					if phase == "unknown-assignment" {
						return nil, unavailable
					}
					if phase == "assigned" {
						return map[string][]string{"gw": {"sam"}}, nil
					}
					return nil, nil
				},
				ListActiveMigrations: func(context.Context) ([]ActiveMigrationSource, error) {
					if phase == "unknown-journal" {
						return nil, unavailable
					}
					if phase == "active" {
						return []ActiveMigrationSource{{FromGatewayID: "gw"}}, nil
					}
					return nil, nil
				},
				WriteHeartbeat: func(context.Context, string, GatewayHeartbeatRecord) error {
					if phase == "write-failed" {
						return unavailable
					}
					return nil
				},
				OwnsEviction: func(context.Context, string) (bool, error) {
					if phase == "unknown-owner" {
						return false, unavailable
					}
					return phase != "shared", nil
				},
				EvictSlug: func(context.Context, string, string) error { calls++; return nil },
			})
			for i, state := range []string{"", pause, "", ""} {
				phase = state
				if err := p.PollOnce(t.Context()); err != nil {
					t.Fatal(err)
				}
				p.WaitBackgroundEvictions()
				if i < 3 && calls != 0 || i == 3 && calls != 1 {
					t.Fatalf("poll %d: evicted %d times", i+1, calls)
				}
			}
		})
	}
}

func TestPollerEvictionStreaksAndActiveMigrationGuard(t *testing.T) {
	var mu sync.Mutex
	var evicted []string
	var heartbeats []GatewayHeartbeatRecord

	pollTick := 0
	poller := NewPoller(PollerDeps{
		EvictAfterStreak: 2,
		Concurrency:      4,
		ListGatewayIDs: func(_ context.Context) ([]string, error) {
			return []string{"shared-1", "shared-2"}, nil
		},
		ListActiveMigrations: func(_ context.Context) ([]ActiveMigrationSource, error) {
			return []ActiveMigrationSource{{FromGatewayID: "shared-2"}}, nil
		},
		ReadAssignedSlugs: func(_ context.Context, ids []string) (map[string][]string, error) {
			out := map[string][]string{}
			for _, id := range ids {
				out[id] = []string{"alice"}
			}
			return out, nil
		},
		FetchFleetState: func(_ context.Context, gwID string) (*GatewayFleetState, error) {
			raw, _ := json.Marshal(map[string]any{
				"status":      "ready",
				"customers":   []string{"alice", "orphan-bob", "mid-mig"},
				"migratingIn": []string{"mid-mig"},
				"version":     "v1.2.3",
			})
			_ = pollTick
			return ParseFleetStateResponse(raw), nil
		},
		WriteHeartbeat: func(_ context.Context, _ string, rec GatewayHeartbeatRecord) error {
			mu.Lock()
			heartbeats = append(heartbeats, rec)
			mu.Unlock()
			return nil
		},
		EvictSlug: func(_ context.Context, gwID, slug string) error {
			mu.Lock()
			evicted = append(evicted, gwID+":"+slug)
			mu.Unlock()
			return nil
		},
	})

	if err := poller.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	poller.WaitBackgroundEvictions()
	if len(evicted) != 0 {
		t.Fatalf("streak 1 should not evict yet, got %v", evicted)
	}
	pollTick++
	if err := poller.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	poller.WaitBackgroundEvictions()
	if len(evicted) != 1 || evicted[0] != "shared-1:orphan-bob" {
		t.Fatalf("expected only shared-1:orphan-bob evicted (shared-2 is migration locked, mid-mig is migratingIn), got %v", evicted)
	}
	if len(heartbeats) != 4 || len(heartbeats[0].MountedCustomers) != 1 || heartbeats[0].MountedCustomers[0] != "alice" {
		t.Fatalf("expected intersected mountedCustomers=[alice], got %+v", heartbeats)
	}
}

func TestHeartbeatRedundancyAndRelocationHelpers(t *testing.T) {
	sa := int64(1000)
	lh := int64(50_000)
	prev := &StoredHeartbeatSummary{
		Status:           "ready",
		MountedCustomers: []string{"bob", "alice"},
		Version:          "v1",
		OpenClawVersion:  "oc1",
		StartedAt:        &sa,
		LastHeartbeatAt:  &lh,
	}
	next := GatewayHeartbeatRecord{
		Status:           "ready",
		MountedCustomers: []string{"alice", "bob"},
		Version:          "v1",
		OpenClawVersion:  "oc1",
		StartedAt:        &sa,
	}
	if !HeartbeatReportIsRedundant(prev, next, 60_000, 30_000) {
		t.Fatal("expected redundant heartbeat report within refresh window")
	}
	if HeartbeatReportIsRedundant(prev, next, 90_000, 30_000) {
		t.Fatal("expected stale heartbeat report past refresh window not to be redundant")
	}
	if !ShouldRelocateOnHeartbeat("ready", 1000, 200_000, 180_000, false) {
		t.Fatal("expected relocation when stale > 180s and no active migration")
	}
	if ShouldRelocateOnHeartbeat("unreachable", 1000, 200_000, 180_000, true) {
		t.Fatal("expected no relocation while active migration running")
	}
}

func TestPollerReadsAssignmentsOncePerTickAfterEveryObservation(t *testing.T) {
	var mu sync.Mutex
	fetched := 0
	var reads [][]string
	down := map[string]bool{"gw-2": true}
	p := NewPoller(PollerDeps{
		Concurrency:    2,
		ListGatewayIDs: func(context.Context) ([]string, error) { return []string{"gw-1", "gw-2", "gw-3"}, nil },
		FetchFleetState: func(_ context.Context, id string) (*GatewayFleetState, error) {
			mu.Lock()
			defer mu.Unlock()
			fetched++
			if down[id] {
				return nil, errors.New("unreachable")
			}
			return &GatewayFleetState{Status: "ready", Users: []string{"sam", "kim"}}, nil
		},
		ReadAssignedSlugs: func(_ context.Context, ids []string) (map[string][]string, error) {
			if fetched != 3 {
				t.Errorf("assignments read after %d of 3 observations", fetched)
			}
			reads = append(reads, slices.Sorted(slices.Values(ids)))
			return map[string][]string{"gw-1": {"sam"}, "gw-3": {"kim"}}, nil
		},
		WriteHeartbeat: func(_ context.Context, id string, rec GatewayHeartbeatRecord) error {
			want := map[string]string{"gw-1": "sam", "gw-3": "kim"}[id]
			if len(rec.MountedCustomers) != 1 || rec.MountedCustomers[0] != want {
				t.Errorf("%s mounted %v", id, rec.MountedCustomers)
			}
			return nil
		},
	})
	if err := p.PollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(reads) != 1 || !slices.Equal(reads[0], []string{"gw-1", "gw-3"}) {
		t.Fatalf("assignment reads %v", reads)
	}
	down["gw-1"], down["gw-3"] = true, true
	fetched = 0
	if err := p.PollOnce(t.Context()); err != nil || len(reads) != 1 {
		t.Fatalf("read assignments with no reachable gateway: %v %v", err, reads)
	}
}
