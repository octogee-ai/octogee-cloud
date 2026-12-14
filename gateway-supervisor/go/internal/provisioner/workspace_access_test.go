package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

type fakeSessionMember struct {
	IdentityID string `json:"identityId"`
	AddedBy    string `json:"addedBy,omitempty"`
}

type fakeOpenClawSharing struct {
	mu       sync.Mutex
	sessions map[string][]fakeSessionMember
	dials    []string
	syncs    []string
}

func (f *fakeOpenClawSharing) dial(_ context.Context, user string) (openClawIdentityConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, user)
	return &fakeSharingConn{f: f, user: user}, nil
}

func (f *fakeOpenClawSharing) take() (dials, syncs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dials, syncs = f.dials, f.syncs
	f.dials, f.syncs = nil, nil
	slices.Sort(syncs)
	return dials, syncs
}

type fakeSharingConn struct {
	f    *fakeOpenClawSharing
	user string
}

func profileOf(user string) string { return "profile-" + user }

func (c *fakeSharingConn) Request(_ context.Context, method string, params any) (any, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	p, _ := params.(map[string]any)
	switch method {
	case "users.self":
		return map[string]any{"profile": map[string]any{"id": profileOf(c.user)}}, nil
	case "sessions.list":
		if c.user != OpenClawProvisionerServiceIdentity {
			return nil, fmt.Errorf("sessions.list as %s", c.user)
		}
		var rows []any
		for key := range c.f.sessions {
			rows = append(rows, map[string]any{"key": key})
		}
		return map[string]any{"sessions": rows}, nil
	case "session.members.listEvidence":
		var members []any
		for _, m := range c.f.sessions[p["sessionKey"].(string)] {
			members = append(members, map[string]any{"identityId": m.IdentityID, "addedBy": m.AddedBy})
		}
		return map[string]any{"members": members}, nil
	case "sessions.channel.sync":
		if c.user != OpenClawProvisionerServiceIdentity {
			return nil, fmt.Errorf("sessions.channel.sync as %s", c.user)
		}
		key := fmt.Sprintf("agent:%s:mattermost:%s:%s", p["agentId"], p["peerKind"], p["peerId"])
		if root, ok := p["threadRootPostId"]; ok {
			key += ":thread:" + root.(string)
		}
		profile := p["profileId"].(string)
		members := slices.DeleteFunc(slices.Clone(c.f.sessions[key]), func(m fakeSessionMember) bool { return m.IdentityID == profile })
		verb := "remove"
		if p["member"] == true {
			verb = "add"
			members = append(members, fakeSessionMember{IdentityID: profile, AddedBy: profileOf(OpenClawProvisionerServiceIdentity)})
		}
		c.f.sessions[key] = members
		c.f.syncs = append(c.f.syncs, verb+" "+profile+" "+key)
		return map[string]any{"key": key, "changed": true}, nil
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}

func (c *fakeSharingConn) Close() {}

func mmid(c byte) string { return strings.Repeat(string(c), 26) }

func TestWorkspaceAccessReconcilerChangesOnlyPlatformGrants(t *testing.T) {
	general := "agent:octogee-alice-coach:mattermost:group:" + mmid('g')
	task := "agent:octogee-alice-coach:mattermost:group:" + mmid('k')
	project := "agent:octogee-alice-proj-demo-coach:mattermost:group:" + mmid('p')
	coach := "agent:octogee-alice-coach:mattermost:group:" + mmid('c')
	thread := general + ":thread:" + mmid('r')
	edge, prov, owner := profileOf(OpenClawEdgeServiceIdentity), profileOf(OpenClawProvisionerServiceIdentity), profileOf("u1")
	oc := &fakeOpenClawSharing{sessions: map[string][]fakeSessionMember{
		general:                          {{profileOf("u1"), edge}, {profileOf("u2"), edge}, {profileOf("u3"), edge}},
		task:                             {{profileOf("u3"), owner}},
		coach:                            {{profileOf("u2"), prov}, {profileOf("u3"), profileOf("u2")}},
		thread:                           {{profileOf("u3"), edge}},
		"agent:octogee-alice-coach:main": {{profileOf("u3"), edge}},
	}}
	snapshot := WorkspaceAccessSnapshot{WorkspaceSlug: "alice", OwnerUID: "u1", Revision: "r1", Members: []WorkspaceAccessMember{
		{UID: "u2", Sessions: []string{general, task}},
		{UID: "u4", Sessions: []string{general, task, project}},
	}}
	reads := 0
	r := &workspaceAccessReconciler{
		read: func(context.Context) (WorkspaceAccessSnapshot, error) { reads++; return snapshot, nil },
		dial: oc.dial,
		log:  func(string) {},
	}
	if err := r.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, syncs := oc.take()
	want := []string{
		"add profile-u2 " + task,
		"add profile-u4 " + general,
		"add profile-u4 " + project,
		"add profile-u4 " + task,
		"remove profile-u2 " + coach,
		"remove profile-u3 " + general,
		"remove profile-u3 " + thread,
	}
	slices.Sort(want)
	if !slices.Equal(syncs, want) {
		t.Fatalf("syncs\n%s\nwant\n%s", strings.Join(syncs, "\n"), strings.Join(want, "\n"))
	}

	if err := r.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if dials, syncs := oc.take(); reads != 2 || len(dials) != 0 || len(syncs) != 0 {
		t.Fatalf("unchanged revision: reads=%d dials=%v syncs=%v", reads, dials, syncs)
	}

	snapshot = WorkspaceAccessSnapshot{WorkspaceSlug: "alice", OwnerUID: "u1", Revision: "r2", Members: []WorkspaceAccessMember{
		{UID: "u4", Sessions: []string{general, task}},
	}}
	if err := r.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	dials, syncs := oc.take()
	want = []string{"remove profile-u2 " + general, "remove profile-u2 " + task, "remove profile-u4 " + project}
	slices.Sort(want)
	if !slices.Equal(syncs, want) {
		t.Fatalf("removal syncs %v, want %v", syncs, want)
	}
	if slices.Contains(dials, "u2") {
		t.Fatal("signed in a removed member")
	}
	if got := oc.sessions[task]; !slices.Contains(got, fakeSessionMember{profileOf("u3"), owner}) {
		t.Fatalf("owner's own grant was removed: %v", got)
	}
}

func TestWorkspaceAccessLoopRunsOnlyOnPerUserGateways(t *testing.T) {
	for _, tc := range []struct {
		name     string
		isolated bool
		identity string
	}{
		{"per-user isolated", true, "per-user"},
		{"shared-operator isolated", true, "shared-operator"},
		{"shared", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			frames := make(chan string, 8)
			var mu sync.Mutex
			hits := map[string]int{}
			var watchBodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				hits[r.URL.Path]++
				mu.Unlock()
				switch r.URL.Path {
				case "/internal/fleet/assignment-watch":
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					mu.Lock()
					watchBodies = append(watchBodies, body)
					mu.Unlock()
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					for {
						select {
						case <-r.Context().Done():
							return
						case f := <-frames:
							_, _ = fmt.Fprintf(w, "data: %s\n\n", f)
							w.(http.Flusher).Flush()
						}
					}
				case "/internal/fleet/workspace-access":
					_ = json.NewEncoder(w).Encode(WorkspaceAccessSnapshot{WorkspaceSlug: "alice", OwnerUID: "u1", Revision: "r1", Members: []WorkspaceAccessMember{}})
				default:
					http.Error(w, "unavailable", 503)
				}
			}))
			defer srv.Close()
			fixture := filepath.Join(root, "token")
			if err := os.WriteFile(fixture, []byte("token"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"OPENCLAW_DIR": root, "GATEWAY_ID": "gw", "OPENCLAW_CONTROL_IDENTITY": tc.identity, "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL}
			lookup := func(k string) string { return env[k] }
			gate := surgeopenclaw.NewReadinessGate(root, "")
			if err := gate.Release("pod"); err != nil {
				t.Fatal(err)
			}
			class := "shared"
			if tc.isolated {
				class = "isolated"
			}
			oc := &fakeOpenClawSharing{sessions: map[string][]fakeSessionMember{}}
			l := NewLifecycleService("gw", class, root, tc.isolated, "alice", NewProvisionerBroker("gw", "gw", lookup, srv.Client()), nil, NewRuntimeTracker(), lookup, func(string) {})
			l.dialOpenClawIdentity = oc.dial
			l.ProcessGate = nil
			stop := l.StartReconcileLoop(t.Context(), gate, true)
			defer stop()
			count := func(path string) int {
				mu.Lock()
				defer mu.Unlock()
				return hits[path]
			}
			assignmentReads := func() int {
				mu.Lock()
				defer mu.Unlock()
				n := 0
				for path, c := range hits {
					if path != "/internal/fleet/assignment-watch" && path != "/internal/fleet/workspace-access" {
						n += c
					}
				}
				return n
			}
			settle := func() { time.Sleep(300 * time.Millisecond) }
			waitFor := func(what string, ok func() bool) {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for !ok() {
					if time.Now().After(deadline) {
						t.Fatalf("timed out waiting for %s", what)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			waitFor("watch", func() bool { return count("/internal/fleet/assignment-watch") > 0 })
			waitFor("initial reconcile", func() bool { return assignmentReads() > 0 })
			settle()
			baseline := assignmentReads()

			frames <- "workspace"
			settle()
			mu.Lock()
			requested := watchBodies[0]["workspaceAccess"] == true
			mu.Unlock()
			dials, _ := oc.take()
			if tc.identity != "per-user" || !tc.isolated {
				if requested || count("/internal/fleet/workspace-access") != 0 || len(dials) != 0 {
					t.Fatalf("workspace access ran: requested=%v reads=%d dials=%v", requested, count("/internal/fleet/workspace-access"), dials)
				}
				return
			}
			if !requested || count("/internal/fleet/workspace-access") != 1 {
				t.Fatalf("workspace frame: requested=%v reads=%d", requested, count("/internal/fleet/workspace-access"))
			}
			if got := assignmentReads(); got != baseline {
				t.Fatalf("workspace frame woke the assignment reconcile: %d -> %d", baseline, got)
			}
			frames <- "changed"
			waitFor("assignment reconcile", func() bool { return assignmentReads() > baseline })
			settle()
			if got := count("/internal/fleet/workspace-access"); got != 1 {
				t.Fatalf("assignment frame woke the workspace reconcile: %d reads", got)
			}
			frames <- "workspace"
			waitFor("second workspace read", func() bool { return count("/internal/fleet/workspace-access") == 2 })
			settle()
			if dials, _ := oc.take(); len(dials) != 0 {
				t.Fatalf("unchanged revision dialed OpenClaw: %v", dials)
			}
		})
	}
}

func TestAssignmentWatchKeepsAssignmentFramesWhenWorkspaceAccessIsRefused(t *testing.T) {
	root := t.TempDir()
	var mu sync.Mutex
	var requested []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		requested = append(requested, body["workspaceAccess"] == true)
		mu.Unlock()
		if body["workspaceAccess"] == true {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: changed\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	fixture := filepath.Join(root, "token")
	if err := os.WriteFile(fixture, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL}
	woke := make(chan struct{}, 1)
	stop := NewProvisionerBroker("gw", "gw", func(k string) string { return env[k] }, srv.Client()).WatchAssignments(t.Context(), func() {
		select {
		case woke <- struct{}{}:
		default:
		}
	}, func() { t.Error("refused watch woke the workspace reconciler") }, func(string) {})
	defer stop()
	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("assignment frames stopped after the workspace subscription was refused")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(requested, []bool{true, false}) {
		t.Fatalf("watch requests %v", requested)
	}
}
