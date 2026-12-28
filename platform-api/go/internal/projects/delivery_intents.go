package projects

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type DeliveryIntent struct {
	WorkspaceSlug  string  `json:"workspaceSlug"`
	ProjectSlug    string  `json:"projectSlug"`
	Kind           string  `json:"kind"`
	StartedAt      int64   `json:"startedAt"`
	PostAttempted  bool    `json:"postAttempted"`
	RecoveryBefore *string `json:"recoveryBefore,omitempty"`
}

type ProjectHandoff struct {
	WorkspaceSlug string         `json:"workspaceSlug"`
	ProjectSlug   string         `json:"projectSlug"`
	Generation    int            `json:"generation"`
	Message       string         `json:"message"`
	Identity      map[string]any `json:"identity"`
}

type DeliveryIntentsStore interface {
	SetRecoveryCursor(context.Context, DeliveryIntent, string) error
	OpenIntent(ctx context.Context, workspaceSlug, projectSlug, kind string, startedAt int64) (*DeliveryIntent, error)
	MarkPostAttempted(ctx context.Context, workspaceSlug, projectSlug, kind string) error
	ReadIntent(ctx context.Context, workspaceSlug, projectSlug, kind string) (*DeliveryIntent, error)
	WriteHandoff(ctx context.Context, h ProjectHandoff) error
	ReadHandoff(ctx context.Context, workspaceSlug, projectSlug string) (*ProjectHandoff, error)
}

type PostgresDeliveryIntentsStore struct {
	pool     *pgxpool.Pool
	intents  string
	handoffs string
}

func NewPostgresDeliveryIntentsStore(pool *pgxpool.Pool, schema string) *PostgresDeliveryIntentsStore {
	return &PostgresDeliveryIntentsStore{
		pool:     pool,
		intents:  pgx.Identifier{schema, "project_agent_delivery_intents"}.Sanitize(),
		handoffs: pgx.Identifier{schema, "project_agent_handoffs"}.Sanitize(),
	}
}

func (s *PostgresDeliveryIntentsStore) OpenIntent(ctx context.Context, workspaceSlug, projectSlug, kind string, startedAt int64) (*DeliveryIntent, error) {
	if s.pool == nil {
		return nil, errors.New("delivery intents pool unavailable")
	}
	var out DeliveryIntent
	err := s.pool.QueryRow(ctx, `
		INSERT INTO `+s.intents+` AS intent (workspace_slug, project_slug, kind, started_at, post_attempted)
		VALUES ($1, $2, $3, $4, false)
		ON CONFLICT (workspace_slug, project_slug, kind) DO UPDATE SET started_at = intent.started_at
		RETURNING workspace_slug, project_slug, kind, started_at, post_attempted, recovery_before
	`, workspaceSlug, projectSlug, kind, startedAt).Scan(
		&out.WorkspaceSlug, &out.ProjectSlug, &out.Kind, &out.StartedAt, &out.PostAttempted, &out.RecoveryBefore,
	)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresDeliveryIntentsStore) MarkPostAttempted(ctx context.Context, workspaceSlug, projectSlug, kind string) error {
	if s.pool == nil {
		return errors.New("delivery intents pool unavailable")
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE `+s.intents+` SET post_attempted = true,recovery_before = NULL
		WHERE workspace_slug = $1 AND project_slug = $2 AND kind = $3
	`, workspaceSlug, projectSlug, kind)
	return err
}

func (s *PostgresDeliveryIntentsStore) ReadIntent(ctx context.Context, workspaceSlug, projectSlug, kind string) (*DeliveryIntent, error) {
	if s.pool == nil {
		return nil, errors.New("delivery intents pool unavailable")
	}
	var out DeliveryIntent
	err := s.pool.QueryRow(ctx, `
		SELECT workspace_slug, project_slug, kind, started_at, post_attempted, recovery_before
		FROM `+s.intents+`
		WHERE workspace_slug = $1 AND project_slug = $2 AND kind = $3
	`, workspaceSlug, projectSlug, kind).Scan(
		&out.WorkspaceSlug, &out.ProjectSlug, &out.Kind, &out.StartedAt, &out.PostAttempted, &out.RecoveryBefore,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *PostgresDeliveryIntentsStore) WriteHandoff(ctx context.Context, h ProjectHandoff) error {
	if s.pool == nil {
		return errors.New("delivery intents pool unavailable")
	}
	raw, err := json.Marshal(h.Identity)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO `+s.handoffs+` AS handoff (workspace_slug, project_slug, generation, message, identity)
		VALUES ($1, $2, $3, $4, $5::jsonb)
		ON CONFLICT (workspace_slug, project_slug) DO UPDATE
		SET generation = EXCLUDED.generation, message = EXCLUDED.message, identity = EXCLUDED.identity
		WHERE handoff.generation <= EXCLUDED.generation
	`, h.WorkspaceSlug, h.ProjectSlug, h.Generation, h.Message, string(raw))
	return err
}

func (s *PostgresDeliveryIntentsStore) ReadHandoff(ctx context.Context, workspaceSlug, projectSlug string) (*ProjectHandoff, error) {
	if s.pool == nil {
		return nil, errors.New("delivery intents pool unavailable")
	}
	var out ProjectHandoff
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT workspace_slug, project_slug, generation, message, identity
		FROM `+s.handoffs+`
		WHERE workspace_slug = $1 AND project_slug = $2
	`, workspaceSlug, projectSlug).Scan(
		&out.WorkspaceSlug, &out.ProjectSlug, &out.Generation, &out.Message, &raw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(raw, &out.Identity)
	return &out, nil
}

type MemoryDeliveryIntentsStore struct {
	mu       sync.Mutex
	intents  map[string]DeliveryIntent
	handoffs map[string]ProjectHandoff
}

func NewMemoryDeliveryIntentsStore() *MemoryDeliveryIntentsStore {
	return &MemoryDeliveryIntentsStore{
		intents:  make(map[string]DeliveryIntent),
		handoffs: make(map[string]ProjectHandoff),
	}
}

func (m *MemoryDeliveryIntentsStore) OpenIntent(_ context.Context, ws, proj, kind string, startedAt int64) (*DeliveryIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ws + ":" + proj + ":" + kind
	if existing, ok := m.intents[k]; ok {
		return &existing, nil
	}
	cur := DeliveryIntent{WorkspaceSlug: ws, ProjectSlug: proj, Kind: kind, StartedAt: startedAt}
	m.intents[k] = cur
	return &cur, nil
}

func (m *MemoryDeliveryIntentsStore) MarkPostAttempted(_ context.Context, ws, proj, kind string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := ws + ":" + proj + ":" + kind
	if cur, ok := m.intents[k]; ok {
		cur.PostAttempted = true
		cur.RecoveryBefore = nil
		m.intents[k] = cur
	}
	return nil
}

func (m *MemoryDeliveryIntentsStore) ReadIntent(_ context.Context, ws, proj, kind string) (*DeliveryIntent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.intents[ws+":"+proj+":"+kind]
	if !ok {
		return nil, nil
	}
	cp := cur
	return &cp, nil
}

func (m *MemoryDeliveryIntentsStore) WriteHandoff(_ context.Context, h ProjectHandoff) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handoffs[h.WorkspaceSlug+":"+h.ProjectSlug] = h
	return nil
}

func (m *MemoryDeliveryIntentsStore) ReadHandoff(_ context.Context, ws, proj string) (*ProjectHandoff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.handoffs[ws+":"+proj]
	if !ok {
		return nil, nil
	}
	cp := h
	return &cp, nil
}

func (s *PostgresDeliveryIntentsStore) SetRecoveryCursor(ctx context.Context, target DeliveryIntent, before string) error {
	_, err := s.pool.Exec(ctx, `UPDATE `+s.intents+` SET recovery_before=$5 WHERE workspace_slug=$1 AND project_slug=$2 AND kind=$3 AND started_at=$4`, target.WorkspaceSlug, target.ProjectSlug, target.Kind, target.StartedAt, before)
	return err
}
func (m *MemoryDeliveryIntentsStore) SetRecoveryCursor(_ context.Context, target DeliveryIntent, before string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := target.WorkspaceSlug + ":" + target.ProjectSlug + ":" + target.Kind
	if current, ok := m.intents[key]; ok && current.StartedAt == target.StartedAt {
		current.RecoveryBefore = &before
		m.intents[key] = current
	}
	return nil
}
