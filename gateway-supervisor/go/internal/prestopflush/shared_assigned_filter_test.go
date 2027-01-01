package prestopflush

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

// touchedUsers lists, per step, the users whose data a flush read or wrote, as
// often as it did.
type touchedUsers struct {
	mu                                            sync.Mutex
	agents, persisted, synced, manifests, uploads []string
}

func (u *touchedUsers) add(list *[]string, value string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	*list = append(*list, value)
	slices.Sort(*list)
}

func (u *touchedUsers) ReadAgentSessions(_ context.Context, _ string, agentID string) ([]AgentSession, error) {
	u.add(&u.agents, agentID)
	return []AgentSession{{Key: "main", SessionID: "s-1", Status: "idle"}}, nil
}

type sharedFlushFixture struct {
	openclawDir string
	tokenPath   string
	lookup      func(string) string
}

func newSharedFlushFixture(t *testing.T, gatewayClass string, onDiskSlugs []string) sharedFlushFixture {
	t.Helper()
	root := t.TempDir()
	openclawDir := filepath.Join(root, ".openclaw")
	for _, slug := range onDiskSlugs {
		blobsDir := filepath.Join(openclawDir, "customers", slug, ".blobs")
		if err := os.MkdirAll(blobsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blobsDir, "note.png"), []byte("png-"+slug), 0o600); err != nil {
			t.Fatal(err)
		}
		agentDir := filepath.Join(openclawDir, "agents", "octogee-"+slug+"-coach", "agent")
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "openclaw-agent.sqlite"), []byte("anchor"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(root, "sa-token")
	if err := os.WriteFile(tokenPath, []byte("sa-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(k string) string {
		switch k {
		case "OPENCLAW_DIR", "OPENCLAW_STATE_DIR":
			return openclawDir
		case "GATEWAY_CLASS":
			return gatewayClass
		case "GATEWAY_ID":
			return "gw-1"
		case "FLEET_BROKER_URL":
			return "http://broker.local"
		case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
			return tokenPath
		default:
			return ""
		}
	}
	return sharedFlushFixture{openclawDir: openclawDir, tokenPath: tokenPath, lookup: lookup}
}

func stepByName(t *testing.T, res fleetbroker.PreStopFlushResult, name string) fleetbroker.PreStopFlushStep {
	t.Helper()
	for _, s := range res.Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("missing step %q in %+v", name, res.Steps)
	return fleetbroker.PreStopFlushStep{}
}

// A shared gateway's disk may still hold users who have moved away. Their
// credentials no longer work here and their data belongs to another gateway.
func TestPreStopFlushTouchesOnlyTheUsersOfThisGateway(t *testing.T) {
	for _, tc := range []struct {
		name, class      string
		assigned, onDisk []string
		rosterStatus     int
		wantUsers        []string
		wantRosterReads  int
		noProjects       bool
	}{
		{"users who moved away", "shared", []string{"alice"}, []string{"alice", "og-eckert", "pipwinter17x"}, http.StatusOK, []string{"alice"}, 1, false},
		{"every user moved away", "shared", nil, []string{"og-eckert", "santaclaus"}, http.StatusOK, nil, 1, false},
		{"the assigned users are unknown", "shared", []string{"alice"}, []string{"alice", "og-eckert"}, http.StatusInternalServerError, nil, 1, false},
		{"a user without files here", "shared", []string{"missing-user"}, []string{"og-eckert"}, http.StatusOK, nil, 1, false},
		{"a dedicated gateway", "dedicated", nil, []string{"alice"}, http.StatusInternalServerError, []string{"alice"}, 0, false},
		{"a dedicated gateway that persists no projects", "dedicated", nil, []string{"alice"}, http.StatusInternalServerError, []string{"alice"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSharedFlushFixture(t, tc.class, tc.onDisk)
			var touched touchedUsers
			rosterReads := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var body struct{ Slug string }
				if r.Body != nil {
					raw, _ := io.ReadAll(r.Body)
					_ = json.Unmarshal(raw, &body)
				}
				signed := func(method, file string) (*http.Response, error) {
					return jsonResponse(http.StatusOK, map[string]any{"url": "https://storage.local/" + body.Slug + file, "method": method, "storage": "gcs", "requiredHeaders": map[string]string{}}, nil), nil
				}
				switch r.Method + " " + r.URL.Path {
				case "POST /internal/fleet/prestop-flush":
					return jsonResponse(http.StatusNoContent, nil, nil), nil
				case "GET /internal/fleet/assigned-users", "POST /internal/fleet/assigned-users":
					rosterReads++
					users := []any{}
					for _, slug := range tc.assigned {
						users = append(users, map[string]any{"slug": slug})
					}
					return jsonResponse(tc.rosterStatus, map[string]any{"users": users}, nil), nil
				case "POST /internal/fleet/blob/manifest/read-url":
					touched.add(&touched.manifests, body.Slug)
					return signed("GET", "/manifest")
				case "POST /internal/fleet/blob/upload-url":
					return signed("PUT", "/upload")
				case "POST /internal/fleet/blob/manifest/write-url":
					return signed("PUT", "/manifest")
				}
				slug, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
				switch r.Method + " " + file {
				case "GET manifest":
					return jsonResponse(http.StatusNotFound, nil, nil), nil
				case "PUT upload":
					touched.add(&touched.uploads, slug)
				case "PUT manifest":
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				return jsonResponse(http.StatusOK, map[string]any{}, nil), nil
			})
			broker := fleetbroker.NewClient("gw-1", "rev-1", fleetbroker.ClientOptions{LookupEnv: fx.lookup, HTTPClient: &http.Client{Transport: rt}})
			persist := func(_ context.Context, slug string) error {
				touched.add(&touched.persisted, slug)
				return nil
			}
			if tc.noProjects {
				persist = nil
			}
			res, err := RunFullFlush(t.Context(), FullFlushOptions{
				LookupEnv:       fx.lookup,
				Broker:          broker,
				SessionReader:   &touched,
				PersistProjects: persist,
				SyncPath: func(_ context.Context, p string) error {
					rel, err := filepath.Rel(filepath.Join(fx.openclawDir, "customers"), p)
					if err != nil {
						return err
					}
					slug, _, _ := strings.Cut(rel, "/")
					touched.add(&touched.synced, slug)
					return nil
				},
				BlobStoreForSlug: func(string) BlobStore { return NewBrokeredBlobStore(broker, rt) },
				MarkPreStop:      func() error { return nil },
				Log:              func(string) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			known := tc.wantRosterReads == 0 || tc.rosterStatus == http.StatusOK
			neverHere := tc.assigned != nil && !slices.Contains(tc.onDisk, tc.assigned[0])
			for _, name := range []string{"session-quiesce", "customer-files", "blob-sync"} {
				step := stepByName(t, res, name)
				if neverHere && name == "customer-files" {
					continue
				}
				if known && step.Status != "done" || !known && (step.Status != "failed" || !strings.Contains(step.Error, "500")) {
					t.Errorf("%s = %+v", name, step)
				}
			}
			if res.OK != known && !neverHere || rosterReads != tc.wantRosterReads {
				t.Errorf("ok = %v after %d roster reads, want %v after %d", res.OK, rosterReads, known, tc.wantRosterReads)
			}
			var wantAgents []string
			if known {
				for _, slug := range append(tc.assigned, tc.wantUsers...) {
					wantAgents = append(wantAgents, "octogee-"+slug+"-coach")
				}
			}
			wantPersisted := tc.wantUsers
			if tc.class == "dedicated" {
				wantPersisted = nil
			}
			for step, lists := range map[string][2][]string{
				"read the sessions of": {touched.agents, slices.Compact(wantAgents)},
				"persisted":            {touched.persisted, wantPersisted},
				"synced":               {slices.Compact(touched.synced), tc.wantUsers},
				"read the manifest of": {slices.Compact(touched.manifests), tc.wantUsers},
				"uploaded for":         {touched.uploads, tc.wantUsers},
			} {
				if !slices.Equal(lists[0], lists[1]) {
					t.Errorf("%s %v, want %v", step, lists[0], lists[1])
				}
			}
			entries, err := os.ReadDir(filepath.Join(fx.openclawDir, "customers"))
			if err != nil || len(entries) != len(tc.onDisk) {
				t.Errorf("user directories = %v, %v, want the %d from before", entries, err, len(tc.onDisk))
			}
		})
	}
}
