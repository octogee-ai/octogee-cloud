package openclawboot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type doctorOutput struct{ stdout, stderr []byte }
type doctorBuffer struct {
	data     []byte
	overflow bool
}

func (b *doctorBuffer) Write(p []byte) (int, error) {
	n := min(doctorOutputLimit-len(b.data), len(p))
	b.data = append(b.data, p[:n]...)
	if n < len(p) {
		b.overflow = true
	}
	return len(p), nil
}

// Use only the installed OpenClaw CLI. Never forward command output into
// boot logs, including when the caller has lost its recovery claim.
func (d *sourceDoctor) run(ctx context.Context, args []string, dir string, env []string, timeout time.Duration, wantExit int) error {
	if err := d.current(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr doctorBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	d.last = doctorOutput{stdout.data, stderr.data}
	if check := d.current(); check != nil {
		return check
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return errors.New("source Doctor command output exceeded evidence limit")
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return errors.New("source Doctor command failed to run")
	}
	if code := cmd.ProcessState.ExitCode(); code != wantExit {
		return fmt.Errorf("source Doctor %s failed (exit %d)", args[0], code)
	}
	return nil
}
func (d *sourceDoctor) descriptor(ctx context.Context, private, id string, env []string) (int, error) {
	file := filepath.Join(private, "absent-schema-probe.sqlite")
	if err := d.run(ctx, []string{"database", "preflight-agent", file, "--agent-id", id, "--json"}, private, env, 180*time.Second, 1); err != nil {
		return 0, err
	}
	var report doctorObject
	if err := json.Unmarshal(d.last.stdout, &report); err != nil {
		return 0, errors.New("invalid OpenClaw agent descriptor")
	}
	found, present := report["foundVersion"]
	v, _ := report["targetVersion"].(float64)
	if report["schema"] != "openclaw.agent-schema-preflight.v1" || report["agentId"] != id || report["databasePath"] != file || report["status"] != "indeterminate" || !present || found != nil || report["requiresWrite"] != false || runtimerestore.PositiveSchemaVersion(v) == 0 {
		return 0, errors.New("OpenClaw agent descriptor does not match the installed artifact")
	}
	return int(v), nil
}

func (d *sourceDoctor) privateRepair(ctx context.Context, private, id string) (int, error) {
	phase := d.diag.phase
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "NO_COLOR=1", "OPENCLAW_STATE_DIR=" + private}
	var version int
	if err := phase("descriptor", func() error {
		var err error
		version, err = d.descriptor(ctx, private, id, env)
		return err
	}); err != nil {
		return 0, err
	}
	if err := phase("pre-metadata", func() error { return d.metadata(ctx, version, false) }); err != nil {
		return 0, err
	}
	configPath := filepath.Join(private, "openclaw.json")
	env = append(env, "HOME="+private, "OPENCLAW_CONFIG_PATH="+configPath, "OPENCLAW_NO_RESPAWN=1", "OPENCLAW_AGENT_STORE_DSN="+d.dsn)
	update := func(config doctorObject) error {
		config["gateway"] = doctorObject{"mode": "local", "bind": "loopback", "port": 18799}
		config["plugins"] = doctorObject{"enabled": false}
		raw, err := json.Marshal(config)
		if err != nil {
			return err
		}
		return atomicfile.ReplaceFileAtomically(configPath, raw, 0600)
	}
	if err := phase("bootstrap", func() error {
		bootstrap := doctorObject{"octogee-source-doctor-bootstrap": doctorObject{"workspace": filepath.Join(private, "bootstrap-workspace")}}
		if err := update(doctorObject{"agents": doctorObject{"ownership": "explicit", "entries": bootstrap}, "database": doctorObject{"engine": "sqlite"}}); err != nil {
			return err
		}
		return d.run(ctx, []string{"setup", "--baseline", "--skip-bootstrap", "--json"}, private, env, 180*time.Second, 0)
	}); err != nil {
		return 0, err
	}
	if err := phase("copy-anchors", func() error {
		initialized, err := snapshot(configPath)
		if err != nil {
			return err
		}
		config, err := parseConfig(initialized.data)
		if err != nil {
			return err
		}
		return d.stage(private, config, update)
	}); err != nil {
		return 0, err
	}
	if err := phase("postgres-doctor", func() error {
		return d.run(ctx, []string{"doctor", "--fix", "--non-interactive"}, private, env, 360*time.Second, 0)
	}); err != nil {
		return 0, err
	}
	return version, nil
}

func (d *sourceDoctor) repair(ctx context.Context, req fleetbroker.SourceDoctorRequest, release string, log func(string)) (err error) {
	d.dsn = d.env("OPENCLAW_AGENT_STORE_DSN")
	if strings.TrimSpace(d.dsn) == "" {
		return errors.New("source Doctor requires OPENCLAW_AGENT_STORE_DSN")
	}
	root := d.env("OPENCLAW_STATE_DIR")
	if root == "" {
		root = d.env("OPENCLAW_DIR")
	}
	if root == "" {
		root = "/home/node/.openclaw"
	}
	d.root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	configPath := d.env("OPENCLAW_CONFIG_PATH")
	if configPath == "" {
		configPath = filepath.Join(d.root, "openclaw.json")
	}
	serving, err := snapshot(configPath)
	if err != nil {
		return err
	}
	config, err := parseConfig(serving.data)
	if err != nil {
		return err
	}
	entries, err := configuredEntries(config)
	if err != nil {
		return err
	}
	if err := d.captureStores(ctx, req, hasUnmatched(config, entries)); err != nil {
		return err
	}
	if req.SchedulerStateRecovery {
		if err := d.checkScheduler(ctx); err != nil {
			return err
		}
	}
	excluded := []string{d.root, configPath}
	workspace := func(v any) {
		if path := text(object(v)["workspace"]); path != "" {
			excluded = append(excluded, path)
		}
	}
	workspace(object(config["agents"])["defaults"])
	for _, v := range entries {
		workspace(v)
	}
	original, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if err := projectServingConfig(config, d.stores, d.env); err != nil {
		return err
	}
	projected, err := json.Marshal(config)
	if err != nil {
		return err
	}
	home := d.env("HOME")
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil {
			return err
		}
	}
	d.diag, err = newDiagnostics(home, excluded, req.RequestID, release, log)
	if err != nil {
		return err
	}
	phase := d.diag.phase
	dir, err := os.MkdirTemp("", "source-doctor-postgres-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, d.diag.seal(d.last))
		}
		err = errors.Join(err, phase("private-cleanup", func() error { return os.RemoveAll(dir) }))
		status := "passed"
		if err != nil {
			status = "failed"
		}
		err = errors.Join(err, d.diag.metadata(status))
	}()
	private, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	version, err := d.privateRepair(ctx, private, req.AgentIDs[0])
	if err != nil {
		return err
	}
	if !req.SchedulerStateRecovery {
		if err := d.diag.seal(d.last); err != nil {
			return err
		}
	}
	if err := phase("post-metadata", func() error { return d.metadata(ctx, version, true) }); err != nil {
		return err
	}
	if err := phase("serving-projection", func() error {
		if err := d.current(); err != nil {
			return err
		}
		if err := serving.unchanged(); err != nil {
			return err
		}
		if !bytes.Equal(original, projected) {
			if err := atomicfile.ReplaceFileAtomically(configPath, projected, serving.info.Mode().Perm()); err != nil {
				return err
			}
		}
		return d.current()
	}); err != nil {
		return err
	}
	if req.SchedulerStateRecovery {
		if err := d.checkScheduler(ctx); err != nil {
			return err
		}
		if err := phase("source-scheduler-doctor", func() error {
			env := append(os.Environ(), "OPENCLAW_STATE_DIR="+d.root, "OPENCLAW_CONFIG_PATH="+configPath, "OPENCLAW_AGENT_STORE_DSN="+d.dsn, "HOME="+home)
			return d.run(ctx, []string{"doctor", "--fix", "--non-interactive"}, "", env, 420*time.Second, 0)
		}); err != nil {
			return err
		}
		if err := d.diag.seal(d.last); err != nil {
			return err
		}
		if err := d.checkScheduler(ctx); err != nil {
			return err
		}
		if err := phase("scheduler-post-metadata", func() error { return d.metadata(ctx, version, true) }); err != nil {
			return err
		}
	}
	return d.current()
}
