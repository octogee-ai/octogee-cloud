package openclawboot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type doctorOps interface {
	runtimerestore.AnchorOps
	SchedulerOwners(context.Context, string) ([]map[string]any, error)
}
type doctorStore struct {
	id     string
	anchor runtimerestore.PostgresAnchor
	file   fileSnapshot
}

type sourceDoctor struct {
	root, dsn, binary string
	env               func(string) string
	assert            func() error
	ops               doctorOps
	stores            []doctorStore
	scheduler         *fileSnapshot
	diag              *doctorDiagnostics
	last              doctorOutput
}

func (d *sourceDoctor) current() error {
	if err := d.assert(); err != nil {
		return err
	}
	for _, s := range d.stores {
		if err := s.file.unchanged(); err != nil {
			return err
		}
		if err := closedAnchor(s.file); err != nil {
			return err
		}
	}
	if d.scheduler != nil {
		return d.scheduler.unchanged()
	}
	return nil
}

func (d *sourceDoctor) captureStores(ctx context.Context, req fleetbroker.SourceDoctorRequest, service bool) error {
	expected := map[string]fleetbroker.PostgresAgentStoreAnchor{}
	for _, s := range req.PostgresAgentStores {
		expected[s.AgentID] = s
	}
	if len(expected) != len(req.AgentIDs) || len(expected) != len(req.PostgresAgentStores) {
		return errors.New("source Doctor PostgreSQL roster mismatch")
	}
	ids := append([]string(nil), req.AgentIDs...)
	if service {
		ids = append(ids, unmatchedAgent)
	}
	usedID, usedSchema := map[string]bool{}, map[string]bool{}
	for _, id := range ids {
		path := runtimerestore.AgentStorePath(d.root, id)
		file, err := snapshot(path)
		if err != nil {
			return err
		}
		if err := closedAnchor(file); err != nil {
			return err
		}
		anchor, err := d.ops.ReadPostgresAgentAnchor(ctx, path)
		if err != nil || anchor == nil {
			return fmt.Errorf("source Doctor requires a PostgreSQL anchor: %s", id)
		}
		if recorded, ok := expected[id]; id != unmatchedAgent && (!ok || recorded.Schema != anchor.Schema || recorded.StoreID != anchor.StoreID) {
			return errors.New("source Doctor PostgreSQL anchors do not match the captured owner roster")
		}
		if usedID[anchor.StoreID] || usedSchema[anchor.Schema] {
			return errors.New("source Doctor anchor alias")
		}
		usedID[anchor.StoreID] = true
		usedSchema[anchor.Schema] = true
		d.stores = append(d.stores, doctorStore{id, *anchor, file})
	}
	return d.current()
}

func (d *sourceDoctor) metadata(ctx context.Context, version int, exact bool) error {
	for _, s := range d.stores {
		if err := d.current(); err != nil {
			return err
		}
		if err := runtimerestore.VerifyAgentSchema(ctx, d.ops, s.anchor, s.id, version, exact); err != nil {
			return fmt.Errorf("source Doctor %w", err)
		}
		if err := d.current(); err != nil {
			return err
		}
	}
	return nil
}

const (
	systemDreamingDeclarationKey = "memory-core:memory-dreaming-promotion"
	schedulerOwnersPostgresQuery = "SELECT DISTINCT agent_id, owner_agent_id, declaration_key FROM $schema.cron_jobs"
)

func isBuiltinSystemCronRow(row map[string]any) bool {
	agent, hasAgent := row["agent_id"]
	owner, hasOwner := row["owner_agent_id"]
	key, hasKey := row["declaration_key"]
	return hasAgent && agent == nil &&
		hasOwner && owner == nil &&
		hasKey && key == systemDreamingDeclarationKey
}

func (d *sourceDoctor) checkScheduler(ctx context.Context) error {
	if err := d.current(); err != nil {
		return err
	}
	file := runtimerestore.LocalStateStorePath(d.root)
	f, _, err := canonicalFile(file)
	if err != nil {
		return err
	}
	_ = f.Close()
	anchor, err := d.ops.ReadPostgresAgentAnchor(ctx, file)
	if err != nil {
		return errors.New("scheduler state anchor unavailable")
	}
	owners := map[string]bool{}
	for _, s := range d.stores {
		if anchor != nil && (s.anchor.Schema == anchor.Schema || s.anchor.StoreID == anchor.StoreID) {
			return errors.New("scheduler state aliases an agent store")
		}
		owners[s.id] = true
	}
	var rows []map[string]any
	if anchor != nil {
		if d.scheduler == nil {
			snap, err := snapshot(file)
			if err != nil {
				return err
			}
			d.scheduler = &snap
		}
		err = runtimerestore.VerifyGatewayStateAnchorInPostgres(ctx, d.ops, fleetbroker.GatewayStateAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema})
		if err != nil {
			return errors.New("invalid scheduler PostgreSQL store")
		}
		rows, err = d.ops.QueryPostgresStore(ctx, *anchor, schedulerOwnersPostgresQuery)
	} else {
		if d.scheduler != nil {
			return errors.New("scheduler PostgreSQL state anchor missing")
		}
		rows, err = d.ops.SchedulerOwners(ctx, file)
	}
	if err != nil {
		return errors.New("scheduler roster unavailable")
	}
	for _, row := range rows {
		if isBuiltinSystemCronRow(row) {
			continue
		}
		id := text(row["agent_id"])
		if id == "" {
			id = unmatchedAgent
		}
		if !owners[id] {
			return errors.New("scheduler source Doctor found jobs outside the captured source roster")
		}
	}
	return d.current()
}

func (d *sourceDoctor) stage(private string, config doctorObject, update func(doctorObject) error) error {
	if err := os.RemoveAll(filepath.Join(private, "agents")); err != nil {
		return err
	}
	entries := doctorObject{}
	for _, s := range d.stores {
		if err := d.current(); err != nil {
			return err
		}
		path := runtimerestore.AgentStorePath(private, s.id)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := privateWrite(path, s.file.data); err != nil {
			return err
		}
		entries[s.id] = doctorObject{"workspace": filepath.Join(private, "workspaces", s.id)}
	}
	config["agents"] = doctorObject{"ownership": "explicit", "entries": entries}
	config["database"] = doctorObject{"engine": "sqlite", "families": doctorObject{"agent": doctorObject{"engine": "postgres"}}, "postgres": doctorObject{"schemaPrefix": "octogee", "connection": doctorObject{"source": "env", "provider": "default", "id": "OPENCLAW_AGENT_STORE_DSN"}}}
	if err := update(config); err != nil {
		return err
	}
	return d.current()
}
