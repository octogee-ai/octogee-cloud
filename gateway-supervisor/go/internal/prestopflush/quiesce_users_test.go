package prestopflush

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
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
