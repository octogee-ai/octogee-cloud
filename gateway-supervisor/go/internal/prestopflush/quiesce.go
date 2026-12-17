package prestopflush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	PreStopSessionQuiesceTimeout = 5 * time.Second
	preStopQuiesceConcurrency    = 4
)

type AgentSession struct {
	Key       string `json:"key"`
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
}

type SessionReader interface {
	ReadAgentSessions(ctx context.Context, stateDir, agentID string) ([]AgentSession, error)
}

const nodeSessionReaderScript = `
import { existsSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';

const storePath = process.argv[1];
if (!existsSync(storePath)) {
  process.stdout.write('[]');
  process.exit(0);
}
const db = new DatabaseSync(storePath, { readOnly: true });
try {
  const rows = db.prepare('SELECT session_key AS key, current_session_id AS sessionId, status FROM session_nodes').all();
  process.stdout.write(JSON.stringify(rows));
} finally {
  db.close();
}
`

type NodeSessionReader struct {
	LookupEnv func(string) string
	AnchorOps runtimerestore.AnchorOps
}

func (r NodeSessionReader) ReadAgentSessions(ctx context.Context, stateDir, agentID string) ([]AgentSession, error) {
	storePath := filepath.Join(stateDir, "agents", agentID, "agent", "openclaw-agent.sqlite")
	if _, err := os.Stat(storePath); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	lookup := r.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	ops := r.AnchorOps
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{LookupEnv: lookup}
	}
	anchor, err := ops.ReadPostgresAgentAnchor(ctx, storePath)
	if err != nil {
		return nil, err
	}
	if anchor != nil {
		rows, err := ops.QueryPostgresStore(
			ctx,
			*anchor,
			`SELECT session_key AS key, current_session_id AS "sessionId", status FROM $schema.session_nodes`,
		)
		if err != nil {
			return nil, err
		}
		sessions := make([]AgentSession, 0, len(rows))
		for _, row := range rows {
			key, _ := row["key"].(string)
			sessionID, _ := row["sessionId"].(string)
			status, _ := row["status"].(string)
			sessions = append(sessions, AgentSession{
				Key:       key,
				SessionID: sessionID,
				Status:    status,
			})
		}
		return sessions, nil
	}
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	cmd := exec.CommandContext(ctx, nodeBin, "--input-type=module", "-e", nodeSessionReaderScript, storePath)
	overrides := map[string]string{
		"PATH":                     lookup("PATH"),
		"OPENCLAW_AGENT_STORE_DSN": lookup("OPENCLAW_AGENT_STORE_DSN"),
	}
	if _, err := os.Stat("/octogee/scripts/package.json"); err == nil {
		overrides["OCTOGEE_CORE_RESOLVE_FROM"] = "/octogee/scripts/package.json"
	} else if _, err := os.Stat("package.json"); err == nil {
		overrides["OCTOGEE_CORE_RESOLVE_FROM"] = "package.json"
	}
	var envList []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if ok && overrides[k] == "" {
			envList = append(envList, entry)
		}
	}
	for k, v := range overrides {
		if v != "" {
			envList = append(envList, k+"="+v)
		}
	}
	cmd.Env = envList
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return nil, errors.New(detail)
	}
	var sessions []AgentSession
	if err := json.Unmarshal(stdout.Bytes(), &sessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

func userAgentIDs(stateDir, slug string) []string {
	seen := map[string]bool{
		identity.AgentIDPrefix + slug + identity.AgentIDSuffix: true,
	}
	agentsDir := filepath.Join(stateDir, "agents")
	entries, err := os.ReadDir(agentsDir)
	if err == nil {
		for _, entry := range entries {
			if entry.IsDir() && sysconfig.AgentIDBelongsToSlug(entry.Name(), slug) {
				seen[entry.Name()] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

type QuiesceResult struct {
	Drained      bool
	RunningCount int
}

type QuiesceOptions struct {
	Timeout  time.Duration
	StateDir string
	Reader   SessionReader
	LogFn    func(string)
	Now      func() time.Time
	Wait     func(context.Context, time.Duration) error
}

func QuiesceUserSessions(ctx context.Context, slug string, opts QuiesceOptions) (QuiesceResult, error) {
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = "."
	}
	reader := opts.Reader
	if reader == nil {
		reader = NodeSessionReader{}
	}
	logFn := opts.LogFn
	if logFn == nil {
		logFn = func(string) {}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	waitFn := opts.Wait
	if waitFn == nil {
		waitFn = func(c context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-c.Done():
				return c.Err()
			case <-t.C:
				return nil
			}
		}
	}
	deadline := nowFn().Add(opts.Timeout)
	runningCount := 0
	for {
		runningCount = 0
		for _, agentID := range userAgentIDs(stateDir, slug) {
			sessions, err := reader.ReadAgentSessions(ctx, stateDir, agentID)
			if err != nil {
				return QuiesceResult{}, err
			}
			for _, s := range sessions {
				if s.Status == "running" {
					runningCount++
				}
			}
		}
		if runningCount == 0 {
			return QuiesceResult{Drained: true, RunningCount: 0}, nil
		}
		logFn(fmt.Sprintf("[quiesce:%s] %d running session(s); waiting", slug, runningCount))
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			break
		}
		pollDelay := time.Second
		if remaining < pollDelay {
			pollDelay = remaining
		}
		if err := waitFn(ctx, pollDelay); err != nil {
			return QuiesceResult{}, err
		}
		if !nowFn().Before(deadline) {
			break
		}
	}
	return QuiesceResult{Drained: false, RunningCount: runningCount}, nil
}

func QuiesceUsers(ctx context.Context, slugs []string, opts QuiesceOptions) error {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	deadline := nowFn().Add(opts.Timeout)
	failures := make([]string, len(slugs))
	slots := make(chan struct{}, preStopQuiesceConcurrency)
	var wg sync.WaitGroup
	for i, slug := range slugs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			userOpts := opts
			userOpts.Timeout = deadline.Sub(nowFn())
			res, err := QuiesceUserSessions(ctx, slug, userOpts)
			if err != nil {
				failures[i] = fmt.Sprintf("%s: %v", slug, err)
			} else if !res.Drained {
				failures[i] = fmt.Sprintf("%s: %d session(s) still running", slug, res.RunningCount)
			}
		}()
	}
	wg.Wait()
	failures = slices.DeleteFunc(failures, func(f string) bool { return f == "" })
	if len(failures) > 0 {
		return fmt.Errorf("[prestop-flush] session quiesce incomplete: %s", strings.Join(failures, "; "))
	}
	return nil
}
