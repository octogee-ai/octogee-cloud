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
	"testing/synctest"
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
	calls    map[string]int
}

func (f *fakeOpenClawSharing) dial(_ context.Context, user string) (openClawIdentityConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dials = append(f.dials, user)
	return &fakeSharingConn{f: f, user: user}, nil
}

func (f *fakeOpenClawSharing) take() (dials, syncs []string, calls map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dials, syncs, calls = f.dials, f.syncs, f.calls
	f.dials, f.syncs, f.calls = nil, nil, nil
	slices.Sort(syncs)
	return dials, syncs, calls
}

type fakeSharingConn struct {
	f    *fakeOpenClawSharing
	user string
}

func profileOf(user string) string { return "profile-" + user }

func (c *fakeSharingConn) Request(_ context.Context, method string, params any) (any, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.calls == nil {
		c.f.calls = map[string]int{}
	}
	c.f.calls[method]++
	p, _ := params.(map[string]any)
	switch method {
	case "users.self":
		return map[string]any{"profile": map[string]any{"id": profileOf(c.user)}}, nil
	case "sessions.list":
		if c.user != OpenClawProvisionerServiceIdentity {
			return nil, fmt.Errorf("sessions.list as %s", c.user)
		}
		var keys []string
		for key := range c.f.sessions {
			if agent, ok := p["agentId"].(string); !ok || strings.HasPrefix(key, "agent:"+agent+":") {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		offset, limit := p["offset"].(int), p["limit"].(int)
		page := keys[min(offset, len(keys)):min(offset+limit, len(keys))]
		var rows []any
		for _, key := range page {
			rows = append(rows, map[string]any{"key": key})
		}
		return map[string]any{"sessions": rows, "hasMore": offset+limit < len(keys)}, nil
	case "session.members.listEvidence":
		var members []any
		for _, m := range c.f.sessions[p["sessionKey"].(string)] {
			members = append(members, map[string]any{"identityId": m.IdentityID, "addedBy": m.AddedBy})
		}
		return map[string]any{"members": members}, nil
	case "sessions.channel.sync":
		key := fmt.Sprintf("agent:%s:mattermost:%s:%s", p["agentId"], p["peerKind"], p["peerId"])
		if root, ok := p["threadRootPostId"]; ok {
			key += ":thread:" + root.(string)
		}
		profile, caller := p["profileId"].(string), profileOf(c.user)
		members := c.f.sessions[key]
		i := slices.IndexFunc(members, func(m fakeSessionMember) bool { return m.IdentityID == profile })
		if p["member"] == true {
			if i >= 0 {
				return map[string]any{"key": key, "changed": false}, nil
			}
			c.f.sessions[key] = append(members, fakeSessionMember{IdentityID: profile, AddedBy: caller})
			c.f.syncs = append(c.f.syncs, "add "+profile+" "+key)
			return map[string]any{"key": key, "changed": true}, nil
		}
		if i < 0 || members[i].AddedBy != caller {
			return map[string]any{"key": key, "changed": false}, nil
		}
		c.f.sessions[key] = slices.Delete(slices.Clone(members), i, i+1)
		c.f.syncs = append(c.f.syncs, "remove "+profile+" "+key+" by "+c.user)
		return map[string]any{"key": key, "changed": true}, nil
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}

func (c *fakeSharingConn) Close() {}

func mmid(c byte) string { return strings.Repeat(string(c), 26) }

func TestWorkspaceAccessReconcilerChangesOnlyPlatformGrants(t *testing.T) {
	general := "agent:octogee-alice-coach:mattermost:group:" + mmid('g')
	publicGeneral := "agent:octogee-alice-coach:mattermost:channel:" + mmid('g')
	task := "agent:octogee-alice-coach:mattermost:group:" + mmid('k')
	project := "agent:octogee-alice-proj-demo-coach:mattermost:group:" + mmid('p')
	coach := "agent:octogee-alice-coach:mattermost:group:" + mmid('c')
	thread := general + ":thread:" + mmid('r')
	edgeID, provID := OpenClawEdgeServiceIdentity, OpenClawProvisionerServiceIdentity
	edge, prov, owner := profileOf(edgeID), profileOf(provID), profileOf("u1")
	oc := &fakeOpenClawSharing{sessions: map[string][]fakeSessionMember{
		general:       {{profileOf("u1"), edge}, {profileOf("u2"), edge}, {profileOf("u3"), edge}, {edge, prov}, {prov, prov}},
		publicGeneral: {{profileOf("u2"), edge}},
		task:          {{profileOf("u3"), owner}},
		coach:         {{profileOf("u2"), prov}, {profileOf("u3"), profileOf("u2")}},
		thread:        {{profileOf("u3"), edge}},
	}}
	for i := range 1100 {
		oc.sessions[fmt.Sprintf("agent:octogee-alice-coach:cron:%04d", i)] = nil
	}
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
	expect := func(step string, want []string) (dials []string, calls map[string]int) {
		t.Helper()
		if err := r.reconcile(t.Context()); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		dials, syncs, calls := oc.take()
		slices.Sort(want)
		if !slices.Equal(syncs, want) {
			t.Fatalf("%s syncs\n%s\nwant\n%s", step, strings.Join(syncs, "\n"), strings.Join(want, "\n"))
		}
		return dials, calls
	}

	_, calls := expect("first pass", []string{
		"add profile-u2 " + task,
		"add profile-u4 " + general,
		"add profile-u4 " + project,
		"add profile-u4 " + task,
		"remove profile-u2 " + coach + " by " + provID,
		"remove profile-u3 " + general + " by " + edgeID,
		"remove profile-u3 " + thread + " by " + edgeID,
	})
	if calls["sessions.list"] != 3 {
		t.Fatalf("first pass listed %d pages", calls["sessions.list"])
	}
	if got := oc.sessions[publicGeneral]; len(got) != 1 {
		t.Fatalf("a listed member's grant on the same channel under another peer kind was revoked: %v", got)
	}

	dials, calls := expect("unchanged revision", nil)
	if reads != 2 || len(dials) != 0 || len(calls) != 0 {
		t.Fatalf("unchanged revision: reads=%d dials=%v calls=%v", reads, dials, calls)
	}

	newTask := "agent:octogee-alice-coach:mattermost:group:" + mmid('n')
	snapshot = WorkspaceAccessSnapshot{WorkspaceSlug: "alice", OwnerUID: "u1", Revision: "r2", Members: []WorkspaceAccessMember{
		{UID: "u2", Sessions: []string{general, task, newTask}},
		{UID: "u4", Sessions: []string{general, task, project, newTask}},
	}}
	dials, calls = expect("new task channel", []string{"add profile-u2 " + newTask, "add profile-u4 " + newTask})
	if len(dials) != 1 || calls["sessions.channel.sync"] != 2 || len(calls) != 1 {
		t.Fatalf("new task channel: dials=%v calls=%v", dials, calls)
	}

	snapshot = WorkspaceAccessSnapshot{WorkspaceSlug: "alice", OwnerUID: "u1", Revision: "r3", Members: []WorkspaceAccessMember{
		{UID: "u4", Sessions: []string{general, task, newTask}},
	}}
	dials, calls = expect("member and project removal", []string{
		"remove profile-u2 " + general + " by " + edgeID,
		"remove profile-u2 " + publicGeneral + " by " + edgeID,
		"remove profile-u2 " + task + " by " + provID,
		"remove profile-u2 " + newTask + " by " + provID,
		"remove profile-u4 " + project + " by " + provID,
	})
	if slices.Contains(dials, "u2") || calls["session.members.listEvidence"] > 8 {
		t.Fatalf("removal: dials=%v calls=%v", dials, calls)
	}
	if got := oc.sessions[task]; !slices.Contains(got, fakeSessionMember{profileOf("u3"), owner}) {
		t.Fatalf("owner's own grant was removed: %v", got)
	}
	if got := oc.sessions[general]; !slices.Contains(got, fakeSessionMember{edge, prov}) || !slices.Contains(got, fakeSessionMember{prov, prov}) {
		t.Fatalf("service identities were revoked: %v", got)
	}
}

func inBubble(body func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) { synctest.Test(t, body) }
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
		t.Run(tc.name, inBubble(func(t *testing.T) {
			root := t.TempDir()
			frames := make(chan string, 8)
			var mu sync.Mutex
			hits := map[string]int{}
			var watchBodies []map[string]any
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			client := srv.Client()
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
			l := NewLifecycleService("gw", class, root, tc.isolated, "alice", NewProvisionerBroker("gw", "gw", lookup, client), nil, NewRuntimeTracker(), lookup, func(string) {})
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
			// Every loop is idle after this, including one that would act a moment later.
			settle := func() {
				time.Sleep(300 * time.Millisecond)
				synctest.Wait()
			}
			settle()
			if count("/internal/fleet/assignment-watch") != 1 || assignmentReads() == 0 {
				t.Fatalf("%d watches and %d assignment reads at the start", count("/internal/fleet/assignment-watch"), assignmentReads())
			}
			baseline := assignmentReads()

			frames <- "workspace"
			settle()
			mu.Lock()
			requested := watchBodies[0]["workspaceAccess"] == true
			mu.Unlock()
			dials, _, _ := oc.take()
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
			settle()
			if got := assignmentReads(); got <= baseline {
				t.Fatalf("assignment frame did not wake the assignment reconcile: %d -> %d", baseline, got)
			}
			if got := count("/internal/fleet/workspace-access"); got != 1 {
				t.Fatalf("assignment frame woke the workspace reconcile: %d reads", got)
			}
			frames <- "workspace"
			settle()
			if got := count("/internal/fleet/workspace-access"); got != 2 {
				t.Fatalf("second workspace frame: %d reads", got)
			}
			if dials, _, _ := oc.take(); len(dials) != 0 {
				t.Fatalf("unchanged revision dialed OpenClaw: %v", dials)
			}
		}))
	}
}

func TestAssignmentWatchKeepsAssignmentFramesWhenWorkspaceAccessIsRefused(t *testing.T) {
	synctest.Test(t, assignmentWatchAfterRefusal)
}

func assignmentWatchAfterRefusal(t *testing.T) {
	root := t.TempDir()
	var mu sync.Mutex
	var requested []bool
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	client := srv.Client()
	fixture := filepath.Join(root, "token")
	if err := os.WriteFile(fixture, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": srv.URL, "OCTOGEE_API_URL": srv.URL}
	woke := make(chan struct{}, 1)
	stop := NewProvisionerBroker("gw", "gw", func(k string) string { return env[k] }, client).WatchAssignments(t.Context(), func() {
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
