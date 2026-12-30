package prestopflush

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type busySessionReader struct {
	mu      sync.Mutex
	active  int
	maxSeen int
	slugs   map[string]bool
}

func (r *busySessionReader) ReadAgentSessions(_ context.Context, _ string, agentID string) ([]AgentSession, error) {
	r.mu.Lock()
	r.active++
	r.maxSeen = max(r.maxSeen, r.active)
	r.slugs[agentID] = true
	r.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
	return []AgentSession{{Key: "k", SessionID: "s", Status: "running"}}, nil
}

func TestQuiesceUsersSharesOneDeadlineAndBoundsConcurrentReads(t *testing.T) {
	slugs := make([]string, 10)
	for i := range slugs {
		slugs[i] = fmt.Sprintf("user%d", i)
	}
	reader := &busySessionReader{slugs: map[string]bool{}}
	budget := 300 * time.Millisecond

	started := time.Now()
	err := QuiesceUsers(context.Background(), slugs, QuiesceOptions{
		Timeout:  budget,
		StateDir: t.TempDir(),
		Reader:   reader,
	})
	elapsed := time.Since(started)

	if elapsed > 4*budget {
		t.Fatalf("quiescing %d busy users took %v; the whole step must stay near its %v budget", len(slugs), elapsed, budget)
	}
	if reader.maxSeen > preStopQuiesceConcurrency {
		t.Fatalf("%d store reads ran at once; at most %d may", reader.maxSeen, preStopQuiesceConcurrency)
	}
	if err == nil {
		t.Fatal("busy users must fail the quiesce step")
	}
	for _, slug := range slugs {
		if !strings.Contains(err.Error(), slug+": 1 session(s) still running") {
			t.Errorf("quiesce failure does not report %s: %v", slug, err)
		}
	}
}

type stubSessionAnchorOps struct {
	runtimerestore.AnchorOps
	anchor   *runtimerestore.PostgresAnchor
	rows     []map[string]any
	gotSQL   string
	gotQuery int
}

func (s *stubSessionAnchorOps) ReadPostgresAgentAnchor(_ context.Context, _ string) (*runtimerestore.PostgresAnchor, error) {
	return s.anchor, nil
}

func (s *stubSessionAnchorOps) QueryPostgresStore(_ context.Context, _ runtimerestore.PostgresAnchor, sql string) ([]map[string]any, error) {
	s.gotQuery++
	s.gotSQL = sql
	return s.rows, nil
}

func TestNodeSessionReaderUsesAnchorOpsForPostgresAnchor(t *testing.T) {
	stateDir := t.TempDir()
	agentID := "octogee-alice-coach"
	storePath := filepath.Join(stateDir, "agents", agentID, "agent", "openclaw-agent.sqlite")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("anchor"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := &stubSessionAnchorOps{
		anchor: &runtimerestore.PostgresAnchor{
			StoreID: "11111111-1111-4111-8111-111111111111",
			Schema:  "octogee_agent_1",
		},
		rows: []map[string]any{
			{"key": "agent:octogee-alice-coach:main", "sessionId": "s-1", "status": "running"},
			{"key": "agent:octogee-alice-coach:aux", "sessionId": "s-2", "status": "idle"},
		},
	}
	reader := NodeSessionReader{
		LookupEnv: func(string) string { return "" },
		AnchorOps: ops,
	}
	sessions, err := reader.ReadAgentSessions(context.Background(), stateDir, agentID)
	if err != nil {
		t.Fatalf("ReadAgentSessions failed: %v", err)
	}
	if ops.gotQuery != 1 || !strings.Contains(ops.gotSQL, "$schema.session_nodes") {
		t.Fatalf("unexpected postgres query count=%d sql=%q", ops.gotQuery, ops.gotSQL)
	}
	if len(sessions) != 2 || sessions[0].Status != "running" || sessions[0].SessionID != "s-1" || sessions[1].Status != "idle" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
}

func TestNodeSessionReaderReadsLocalSQLiteWithoutNode(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	stateDir := t.TempDir()
	agentID := "octogee-alice-coach"
	storePath := filepath.Join(stateDir, "agents", agentID, "agent", "openclaw-agent.sqlite")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", storePath,
		`PRAGMA journal_mode = WAL;
CREATE TABLE session_nodes (session_key TEXT PRIMARY KEY, current_session_id TEXT, status TEXT);
INSERT INTO session_nodes VALUES ('agent:octogee-alice-coach:main', 'sess-1', 'running');
INSERT INTO session_nodes VALUES ('agent:octogee-alice-coach:sub', 'sess-2', 'idle');`,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("init sqlite: %v %s", err, out)
	}
	reader := NodeSessionReader{}
	sessions, err := reader.ReadAgentSessions(context.Background(), stateDir, agentID)
	if err != nil {
		t.Fatalf("ReadAgentSessions failed: %v", err)
	}
	if len(sessions) != 2 || sessions[0].Key != "agent:octogee-alice-coach:main" || sessions[0].SessionID != "sess-1" || sessions[0].Status != "running" || sessions[1].Status != "idle" {
		t.Fatalf("unexpected sessions: %+v", sessions)
	}
}
