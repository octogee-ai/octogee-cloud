package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const freshCoach = "octogee-alice-coach"
const archiveFixtureName = "fixture.jsonl.reset.2026-12-13"

type storeFixture struct {
	runtimerestore.AnchorOps
	agent, state fleetbroker.AgentAnchor
	observed     fleetbroker.AgentAnchorsResponse
	receipt      *fleetbroker.ReportAgentAnchorsInput
	transferred  bool
	failure      string
}

func (f *storeFixture) ReadPostgresAgentAnchor(_ context.Context, path string) (*runtimerestore.PostgresAnchor, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	a := f.agent
	if strings.HasSuffix(path, "/state/openclaw.sqlite") {
		a = f.state
	}
	return &runtimerestore.PostgresAnchor{StoreID: a.StoreID, Schema: a.Schema}, nil
}
func (f *storeFixture) QueryPostgresStore(_ context.Context, a runtimerestore.PostgresAnchor, query string) ([]map[string]any, error) {
	if strings.Contains(query, "session_transcript_archives") {
		return []map[string]any{{"archive_name": archiveFixtureName, "archive_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte("history")))}}, nil
	}
	return []map[string]any{{"store_id": a.StoreID, "agent_id": freshCoach}}, nil
}
func (f *storeFixture) QueryWithValues(_ context.Context, _ runtimerestore.PostgresAnchor, query string, _ ...string) ([]map[string]any, error) {
	if strings.Contains(query, "pg_namespace") {
		return []map[string]any{{"own": f.failure != "owner"}}, nil
	}
	data := "history"
	if f.failure == "corrupt" {
		data = "other"
	}
	return []map[string]any{{"data": base64.StdEncoding.EncodeToString([]byte(data))}}, nil
}
func (f *storeFixture) TransferTranscripts(_ context.Context, source, destination fleetbroker.AgentAnchor) error {
	if f.failure == "transfer" || source != f.observed.TranscriptSources[0] || destination != f.agent {
		return errFreshStore
	}
	f.transferred = true
	return nil
}
func (f *storeFixture) ReadAgentAnchors(_ context.Context, in fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error) {
	if in.UID != "owner" || in.Slug != "alice" || in.FreshRuntimeStoreRestore == nil || in.FreshRuntimeStoreRestore.AttemptID != "attempt" || in.FreshRuntimeStoreRestore.AssignmentEpoch != 8 || len(in.ConfiguredAgentIDs) != 1 || in.ConfiguredAgentIDs[0] != freshCoach {
		return fleetbroker.AgentAnchorsResponse{}, errFreshStore
	}
	return f.observed, nil
}
func (f *storeFixture) ReportAgentAnchors(_ context.Context, in fleetbroker.ReportAgentAnchorsInput) error {
	if !f.transferred {
		return errors.New("reported before copying transcripts")
	}
	f.receipt = &in
	return nil
}
func dispatchFixture() RestoreAuthority {
	return RestoreAuthority{UID: "owner", Slug: "alice", GatewayID: "gw-test", FromGatewayID: "source", OperationID: "op", AttemptID: "attempt", MigrationID: "mig-1", Phase: "dispatched", AssignmentEpoch: 8, ClaimStartedAt: 5, DispatchedAt: 6, DispatchClaimStartedAt: 5, FreshRuntimeStores: true, ExpectedSystemConfigCommit: strings.Repeat("f", 40)}
}

func TestFreshAnchorReceipt(t *testing.T) {
	for _, name := range []string{"isolated", "shared", "transfer", "corrupt", "prior", "owner", "source schema", "source ID", "abandoned", "expired", "unexpected store", "replay changed"} {
		t.Run(name, func(t *testing.T) {
			src := fleetbroker.AgentAnchor{AgentID: freshCoach, StoreID: "11111111-1111-4111-8111-111111111111", Schema: "source"}
			f := &storeFixture{failure: name, agent: fleetbroker.AgentAnchor{AgentID: freshCoach, StoreID: "22222222-2222-4222-8222-222222222222", Schema: "new_agent"}, state: fleetbroker.AgentAnchor{StoreID: "33333333-3333-4333-8333-333333333333", Schema: "new_state"}}
			f.observed = fleetbroker.AgentAnchorsResponse{FreshRuntimeStoreState: "new", Anchors: []fleetbroker.AgentAnchor{}, TranscriptSources: []fleetbroker.AgentAnchor{src}, SourceAnchorFingerprints: fingerprints(src.StoreID, src.Schema)}
			root := t.TempDir()
			s := freshStores{root: root, authority: dispatchFixture(), ids: []string{freshCoach}, isolated: name != "shared", broker: f, ops: f, current: func() error {
				if name == "expired" && f.transferred {
					return errFreshDispatch
				}
				return nil
			}}
			write := func(path, value string) {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			path := runtimerestore.AgentStorePath(root, freshCoach)
			if s.isolated {
				write(runtimerestore.LocalStateStorePath(root), "state")
			}
			switch name {
			case "prior":
				write(path, "previous occupant")
			case "abandoned":
				write(s.marker(), `{"uid":"another"}`)
			case "source schema":
				f.agent.Schema = src.Schema
			case "source ID":
				f.state.StoreID = src.StoreID
			case "unexpected store":
				f.observed.Anchors = []fleetbroker.AgentAnchor{src}
			}
			err := s.prepare(t.Context())
			if err == nil {
				write(path, "initialized")
				err = s.report(t.Context())
			}
			if name != "isolated" && name != "shared" && name != "replay changed" {
				if err == nil || f.receipt != nil {
					t.Fatal("reported invalid custody", f.receipt, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			r := f.receipt
			if r == nil || r.UID != "owner" || r.Slug != "alice" || *r.FreshRuntimeStoreRestore != *s.scope() || len(r.Anchors) != 1 || r.Anchors[0] != f.agent || (r.State != nil) != s.isolated {
				t.Fatal(r)
			}
			data, err := os.ReadFile(filepath.Join(root, "agents", freshCoach, "sessions", archiveFixtureName))
			if err != nil || string(data) != "history" {
				t.Fatal(string(data), err)
			}
			f.observed.FreshRuntimeStoreState = "bound"
			f.observed.Anchors = r.Anchors
			f.observed.TranscriptSources = []fleetbroker.AgentAnchor{}
			if name == "replay changed" {
				f.agent.Schema = "unrelated"
			}
			if err := s.prepare(t.Context()); (err != nil) != (name == "replay changed") {
				t.Fatal("bound replay", err)
			}
		})
	}
}

func TestFreshSignedDispatch(t *testing.T) {
	public, key := testEd25519Pair(t)
	var logs []string
	m := MigrationHTTPState{GatewayID: "gw-test", PublicKey: public, Log: func(s string) {
		if strings.HasPrefix(s, "[fresh-restore]") {
			logs = append(logs, s)
		}
	}}
	for _, test := range []struct {
		name string
		want int
	}{{"minimal", 409}, {"wrong route", 400}, {"stale", 400}, {"signature", 401}, {"unfenced", 400}} {
		t.Run(test.name, func(t *testing.T) {
			a := dispatchFixture()
			if test.name == "stale" {
				a.MigrationID = "old"
			}
			snap := map[string]any{"uid": "owner", "slug": "alice", "gatewayId": "gw-test", "status": "complete", "runtimeMutationFenced": test.name != "unfenced", "restoreAuthority": a}
			body := map[string]any{"uid": "owner", "slug": "alice", "migrationId": "mig-1", "snapshot": snap, "freshRuntimeStores": true, "expectedSystemConfigCommit": a.ExpectedSystemConfigCommit, "workspaceCommits": map[string]string{"workspace": strings.Repeat("a", 40)}}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			path := "/resume-restore/gw-test"
			if test.name == "wrong route" {
				path = "/restore/gw-test"
			}
			req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
			if test.name != "signature" {
				req.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID("mig-1", m.GatewayID), RawBody: string(raw)}, time.Now().UnixMilli()))
			}
			rec := httptest.NewRecorder()
			logs = nil
			m.HandleRestore(rec, req, m.GatewayID)
			if test.want == http.StatusConflict {
				if len(logs) != 1 || logs[0] != "[fresh-restore] failed step=validate-runtime" || strings.TrimSpace(rec.Body.String()) != `{"error":"fresh target restore not confirmed"}` {
					t.Fatalf("unexpected restore diagnostics: logs=%q response=%s", logs, rec.Body.String())
				}
			} else if len(logs) != 0 {
				t.Fatalf("logged restore steps for rejected dispatch: %q", logs)
			}
			if rec.Code != test.want || strings.Contains(rec.Body.String(), `"restored":true`) {
				t.Fatal(rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRestoreConversation(t *testing.T) {
	owner, coach, channel, post, thread := strings.Repeat("a", 26), strings.Repeat("b", 26), strings.Repeat("c", 26), strings.Repeat("d", 26), strings.Repeat("e", 26)
	snap := BrokerUserSnapshot{CoachToken: "fixture", CustomerMMUserID: &owner, CoachMMUserID: &coach, Channels: []ChannelBinding{{Scope: "workspace", Kind: "coach-dm", ChannelID: channel}}}
	for _, bad := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("missing coach identity")
			}
			switch strings.TrimPrefix(r.URL.Path, "/api/v4/") {
			case "users/me":
				fmt.Fprintf(w, `{"id":%q}`, coach)
			case "channels/" + channel:
				fmt.Fprintf(w, `{"id":%q,"type":"P"}`, channel)
			case "channels/" + channel + "/members/" + owner:
				fmt.Fprintf(w, `{"channel_id":%q,"user_id":%q}`, channel, owner)
			case "channels/" + channel + "/posts":
				fmt.Fprintf(w, `{"order":[%[1]q],"posts":{%[1]q:{"channel_id":%[2]q,"root_id":%[3]q}}}`, post, channel, thread)
			case "posts/" + thread:
				id := channel
				if bad {
					id = owner
				}
				fmt.Fprintf(w, `{"id":%q,"channel_id":%q}`, thread, id)
			default:
				http.NotFound(w, r)
			}
		}))
		err := verifyRestoredConversation(t.Context(), &snap, server.URL)
		server.Close()
		if (err != nil) != bad {
			t.Fatal(err)
		}
	}
}
