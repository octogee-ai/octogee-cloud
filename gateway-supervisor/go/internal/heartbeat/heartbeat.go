package heartbeat

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

const (
	DefaultDir     = "/tmp/octogee-runners"
	DefaultStaleMs = int64(45_000)
)

type RunnerHeartbeat struct {
	Name         string `json:"name"`
	Running      bool   `json:"running"`
	StartedAt    int64  `json:"startedAt"`
	Restarts     int    `json:"restarts"`
	LastExitCode *int   `json:"lastExitCode"`
	Ts           int64  `json:"ts"`
}

func DefaultHeartbeatDir(lookup func(string) (string, bool)) string {
	if v, ok := lookup("OCTOGEE_RUNNER_HEARTBEAT_DIR"); ok {
		return v
	}
	return DefaultDir
}

func WriteHeartbeat(dir string, hb RunnerHeartbeat) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(hb)
	if err != nil {
		return err
	}
	target := filepath.Join(dir, hb.Name+".json")
	return atomicfile.ReplaceFileAtomically(target, data, 0o644)
}

type rawHeartbeat struct {
	Name         *string `json:"name"`
	Running      *bool   `json:"running"`
	StartedAt    int64   `json:"startedAt"`
	Restarts     int     `json:"restarts"`
	LastExitCode *int    `json:"lastExitCode"`
	Ts           int64   `json:"ts"`
}

func ReadHeartbeats(dir string) []RunnerHeartbeat {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	var out []RunnerHeartbeat
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var parsed rawHeartbeat
		if err := json.Unmarshal(raw, &parsed); err != nil {
			continue
		}
		if parsed.Name == nil || parsed.Running == nil {
			continue
		}
		out = append(out, RunnerHeartbeat{
			Name:         *parsed.Name,
			Running:      *parsed.Running,
			StartedAt:    parsed.StartedAt,
			Restarts:     parsed.Restarts,
			LastExitCode: parsed.LastExitCode,
			Ts:           parsed.Ts,
		})
	}
	return out
}

func EscapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

func RenderPrometheus(heartbeats []RunnerHeartbeat, nowMs int64, staleMs int64) string {
	var b strings.Builder
	b.WriteString("# HELP octogee_runner_up Whether the in-pod runner is currently alive (supervisor running + fresh heartbeat).\n")
	b.WriteString("# TYPE octogee_runner_up gauge\n")
	for _, hb := range heartbeats {
		fresh := nowMs-hb.Ts < staleMs
		up := 0
		if hb.Running && fresh {
			up = 1
		}
		fmt.Fprintf(&b, "octogee_runner_up{runner=\"%s\"} %d\n", EscapeLabel(hb.Name), up)
	}
	b.WriteString("# HELP octogee_runner_restart_total Times the runner child has been restarted by its supervisor.\n")
	b.WriteString("# TYPE octogee_runner_restart_total counter\n")
	for _, hb := range heartbeats {
		fmt.Fprintf(&b, "octogee_runner_restart_total{runner=\"%s\"} %d\n", EscapeLabel(hb.Name), hb.Restarts)
	}
	b.WriteString("# HELP octogee_runner_last_start_timestamp_seconds Unix time of the runner child's most recent start.\n")
	b.WriteString("# TYPE octogee_runner_last_start_timestamp_seconds gauge\n")
	for _, hb := range heartbeats {
		fmt.Fprintf(&b, "octogee_runner_last_start_timestamp_seconds{runner=\"%s\"} %.3f\n", EscapeLabel(hb.Name), float64(hb.StartedAt)/1000.0)
	}
	return b.String()
}
