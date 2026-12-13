package artifacts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultLeaseDuration = 5 * time.Minute
	DefaultMaxAttempts   = 3
	InvalidLeaseMessage  = "artifact lease is invalid or expired"
)

var (
	workerIDRe      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{2,127}$`)
	attemptSegRe    = regexp.MustCompile(`^[1-9]\d*$`)
	errNotClaimable = errors.New("artifact job is not claimable")
)

type ArtifactOwnership struct {
	OwnerUID          string
	WorkspaceSlug     string
	WorkspaceOwnerUID string
}

type ArtifactClaim struct {
	Job        ArtifactJob `json:"job"`
	LeaseToken string      `json:"leaseToken"`
}

type VerifiedArtifactSource struct {
	SHA256     string `json:"sha256"`
	ByteLength int    `json:"byteLength"`
}

type ArtifactJobStore interface {
	CreateIfAbsent(ctx context.Context, job ArtifactJob) (ArtifactJob, error)
	Get(ctx context.Context, artifactID string) (*ArtifactJob, error)
	FindClaimable(ctx context.Context, nowISO string, limit int) ([]string, error)
	Transact(ctx context.Context, artifactID string, update func(current *ArtifactJob) (ArtifactJob, error)) (ArtifactJob, error)
}

type PostgresArtifactJobStore struct {
	pool   *pgxpool.Pool
	schema string
}

func NewPostgresArtifactJobStore(pool *pgxpool.Pool, schema string) *PostgresArtifactJobStore {
	if schema == "" {
		schema = "public"
	}
	return &PostgresArtifactJobStore{pool: pool, schema: schema}
}

func (s *PostgresArtifactJobStore) tableName() string {
	return pgx.Identifier{s.schema, "chat_artifact_jobs"}.Sanitize()
}

func (s *PostgresArtifactJobStore) deletionTable() string {
	return pgx.Identifier{s.schema, "user_deletion_jobs"}.Sanitize()
}

func (s *PostgresArtifactJobStore) CreateIfAbsent(ctx context.Context, job ArtifactJob) (ArtifactJob, error) {
	raw, err := json.Marshal(job)
	if err != nil {
		return ArtifactJob{}, err
	}
	var leaseExpires *string
	if job.Lease != nil && job.Lease.ExpiresAt != "" {
		v := job.Lease.ExpiresAt
		leaseExpires = &v
	}
	tenthParam := "$" + "10"
	q := fmt.Sprintf(
		`INSERT INTO %s (artifact_id, owner_uid, workspace_slug, workspace_owner_uid, status, attempt, lease_expires_at, job, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, %s)
		 ON CONFLICT (artifact_id) DO NOTHING`,
		s.tableName(),
		tenthParam,
	)
	if _, err := s.pool.Exec(ctx, q,
		job.ArtifactID, job.OwnerUID, job.WorkspaceSlug, job.WorkspaceOwnerUID,
		job.Status, job.Attempt, leaseExpires, string(raw), job.CreatedAt, job.UpdatedAt,
	); err != nil {
		return ArtifactJob{}, err
	}
	existing, err := s.Get(ctx, job.ArtifactID)
	if err != nil {
		return ArtifactJob{}, err
	}
	if existing == nil {
		return ArtifactJob{}, errors.New("artifact job missing after insert")
	}
	return *existing, nil
}

func (s *PostgresArtifactJobStore) Get(ctx context.Context, artifactID string) (*ArtifactJob, error) {
	q := fmt.Sprintf(`SELECT job FROM %s WHERE artifact_id = $1`, s.tableName())
	var raw []byte
	err := s.pool.QueryRow(ctx, q, artifactID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var job ArtifactJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (s *PostgresArtifactJobStore) FindClaimable(ctx context.Context, nowISO string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	q := fmt.Sprintf(
		`SELECT artifact_id FROM %s AS job
		 WHERE (status = 'queued' OR (status = 'processing' AND lease_expires_at <= $1))
           AND NOT EXISTS (SELECT 1 FROM %s WHERE uid=job.owner_uid AND status<>'verified')
		 ORDER BY created_at,artifact_id
		 LIMIT $2`,
		s.tableName(), s.deletionTable(),
	)
	rows, err := s.pool.Query(ctx, q, nowISO, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PostgresArtifactJobStore) Transact(ctx context.Context, artifactID string, update func(current *ArtifactJob) (ArtifactJob, error)) (ArtifactJob, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ArtifactJob{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qSel := fmt.Sprintf(`SELECT job FROM %s WHERE artifact_id = $1 FOR UPDATE`, s.tableName())
	var raw []byte
	var current *ArtifactJob
	err = tx.QueryRow(ctx, qSel, artifactID).Scan(&raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ArtifactJob{}, err
	}
	if err == nil {
		var job ArtifactJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return ArtifactJob{}, err
		}
		current = &job
	}
	next, err := update(current)
	if err != nil {
		return ArtifactJob{}, err
	}
	// Admission can arrive between queue selection and row locking. Keep
	// existing leases renewable while refusing every new processing attempt.
	if next.Status == "processing" && (current == nil || next.Attempt != current.Attempt) {
		var deleting bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+s.deletionTable()+" WHERE uid=$1 AND status<>'verified')", next.OwnerUID).Scan(&deleting); err != nil {
			return ArtifactJob{}, err
		}
		if deleting {
			return ArtifactJob{}, errNotClaimable
		}
	}
	nextRaw, err := json.Marshal(next)
	if err != nil {
		return ArtifactJob{}, err
	}
	var leaseExpires *string
	if next.Lease != nil && next.Lease.ExpiresAt != "" {
		v := next.Lease.ExpiresAt
		leaseExpires = &v
	}
	qUpd := fmt.Sprintf(
		`UPDATE %s SET status = $2, attempt = $3, lease_expires_at = $4, job = $5::jsonb, updated_at = $6 WHERE artifact_id = $1`,
		s.tableName(),
	)
	if _, err := tx.Exec(ctx, qUpd, artifactID, next.Status, next.Attempt, leaseExpires, string(nextRaw), next.UpdatedAt); err != nil {
		return ArtifactJob{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ArtifactJob{}, err
	}
	return next, nil
}

type MemoryArtifactJobStore struct {
	mu   sync.Mutex
	jobs map[string]ArtifactJob
}

func NewMemoryArtifactJobStore() *MemoryArtifactJobStore {
	return &MemoryArtifactJobStore{jobs: make(map[string]ArtifactJob)}
}

func cloneJob(j ArtifactJob) ArtifactJob {
	raw, _ := json.Marshal(j)
	var out ArtifactJob
	_ = json.Unmarshal(raw, &out)
	return out
}

func (m *MemoryArtifactJobStore) CreateIfAbsent(_ context.Context, job ArtifactJob) (ArtifactJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.jobs[job.ArtifactID]; ok {
		return cloneJob(existing), nil
	}
	m.jobs[job.ArtifactID] = cloneJob(job)
	return cloneJob(job), nil
}

func (m *MemoryArtifactJobStore) Get(_ context.Context, artifactID string) (*ArtifactJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[artifactID]
	if !ok {
		return nil, nil
	}
	cp := cloneJob(job)
	return &cp, nil
}

func (m *MemoryArtifactJobStore) FindClaimable(_ context.Context, nowISO string, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []ArtifactJob
	for _, job := range m.jobs {
		if job.Status == "queued" || (job.Status == "processing" && job.Lease != nil && job.Lease.ExpiresAt <= nowISO) {
			list = append(list, job)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt < list[j].CreatedAt
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	ids := make([]string, len(list))
	for i, j := range list {
		ids[i] = j.ArtifactID
	}
	return ids, nil
}

func (m *MemoryArtifactJobStore) Transact(_ context.Context, artifactID string, update func(current *ArtifactJob) (ArtifactJob, error)) (ArtifactJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur *ArtifactJob
	if existing, ok := m.jobs[artifactID]; ok {
		cp := cloneJob(existing)
		cur = &cp
	}
	next, err := update(cur)
	if err != nil {
		return ArtifactJob{}, err
	}
	m.jobs[artifactID] = cloneJob(next)
	return cloneJob(next), nil
}

type RegistryOptions struct {
	Now         func() time.Time
	LeaseToken  func() string
	LeaseTTL    time.Duration
	MaxAttempts int
}

type Registry struct {
	store       ArtifactJobStore
	now         func() time.Time
	leaseToken  func() string
	leaseTTL    time.Duration
	maxAttempts int
}

func NewRegistry(store ArtifactJobStore, opts RegistryOptions) *Registry {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tokFn := opts.LeaseToken
	if tokFn == nil {
		tokFn = randomLeaseToken
	}
	ttl := opts.LeaseTTL
	if ttl <= 0 {
		ttl = DefaultLeaseDuration
	}
	maxAtt := opts.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = DefaultMaxAttempts
	}
	return &Registry{
		store:       store,
		now:         nowFn,
		leaseToken:  tokFn,
		leaseTTL:    ttl,
		maxAttempts: maxAtt,
	}
}

func randomLeaseToken() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func leaseIsActive(job *ArtifactJob, workerID, token string, now time.Time) bool {
	if job == nil || job.Status != "processing" || job.Lease == nil {
		return false
	}
	if job.Lease.WorkerID != workerID || job.Lease.TokenHash != tokenHash(token) {
		return false
	}
	exp, err := time.Parse(time.RFC3339Nano, job.Lease.ExpiresAt)
	if err != nil {
		return false
	}
	return exp.After(now)
}

func matchesAttemptPath(objectPath, artifactID, suffix string) bool {
	prefix := "chat-artifacts/" + artifactID + "/attempts/"
	if !strings.HasPrefix(objectPath, prefix) {
		return false
	}
	rem := strings.TrimPrefix(objectPath, prefix)
	slash := strings.IndexByte(rem, '/')
	if slash < 1 || rem[slash:] != suffix {
		return false
	}
	attempt := rem[:slash]
	if !attemptSegRe.MatchString(attempt) {
		return false
	}
	_, err := strconv.Atoi(attempt)
	return err == nil
}

func AssertOutputMetadata(artifactID string, output ArtifactOutputObject) error {
	if !SHA256HexRe.MatchString(output.SHA256) || output.ByteLength < 1 {
		return &ContractError{Message: "invalid artifact output metadata"}
	}
	if output.Kind == "markdown" {
		if !matchesAttemptPath(output.ObjectPath, artifactID, "/markdown.md") ||
			output.MediaType != "text/markdown; charset=utf-8" ||
			output.ByteLength > 8*1024*1024 {
			return &ContractError{Message: "invalid artifact Markdown output"}
		}
		return nil
	}
	if output.Kind == "page" {
		if output.PageNumber < 1 || output.PageNumber > 500 ||
			!matchesAttemptPath(output.ObjectPath, artifactID, fmt.Sprintf("/pages/%d.webp", output.PageNumber)) ||
			output.MediaType != "image/webp" ||
			output.ByteLength > 4*1024*1024 {
			return &ContractError{Message: "invalid artifact page output"}
		}
		return nil
	}
	return &ContractError{Message: "invalid artifact output metadata"}
}

func (r *Registry) Enqueue(ctx context.Context, req ArtifactRequest, ownership ArtifactOwnership) (ArtifactJob, error) {
	if ownership.OwnerUID == "" {
		return ArtifactJob{}, errors.New("invalid artifact owner uid")
	}
	if ownership.WorkspaceSlug == "" {
		return ArtifactJob{}, errors.New("invalid artifact workspace slug")
	}
	if ownership.WorkspaceOwnerUID == "" {
		return ArtifactJob{}, errors.New("invalid artifact workspace owner uid")
	}
	nowISO := r.now().UTC().Format(time.RFC3339Nano)
	return r.store.CreateIfAbsent(ctx, ArtifactJob{
		SchemaVersion:     1,
		ArtifactID:        ArtifactJobID(req),
		OwnerUID:          ownership.OwnerUID,
		WorkspaceSlug:     ownership.WorkspaceSlug,
		WorkspaceOwnerUID: ownership.WorkspaceOwnerUID,
		Request:           req,
		Status:            "queued",
		Attempt:           0,
		CreatedAt:         nowISO,
		UpdatedAt:         nowISO,
	})
}

func (r *Registry) Get(ctx context.Context, artifactID string) (*ArtifactJob, error) {
	return r.store.Get(ctx, artifactID)
}

func (r *Registry) ClaimNext(ctx context.Context, workerID string) (*ArtifactClaim, error) {
	if !workerIDRe.MatchString(workerID) {
		return nil, &ContractError{Message: "invalid artifact worker id"}
	}
	now := r.now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	ids, err := r.store.FindClaimable(ctx, nowISO, 20)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		token := r.leaseToken()
		if len(token) < 32 || len(token) > 256 {
			return nil, errors.New("invalid artifact lease token")
		}
		job, err := r.store.Transact(ctx, id, func(current *ArtifactJob) (ArtifactJob, error) {
			if current == nil {
				return ArtifactJob{}, errors.New("artifact job disappeared")
			}
			expired := false
			if current.Status == "processing" && current.Lease != nil {
				if exp, perr := time.Parse(time.RFC3339Nano, current.Lease.ExpiresAt); perr == nil && !exp.After(now) {
					expired = true
				}
			}
			if current.Status != "queued" && !expired {
				return ArtifactJob{}, errNotClaimable
			}
			if expired && current.Attempt >= r.maxAttempts {
				out := *current
				out.Status = "failed"
				out.UpdatedAt = nowISO
				out.Lease = nil
				out.Staged = nil
				out.Result = nil
				out.Failure = &ArtifactFailure{
					Code:        "attempts_exhausted",
					Message:     fmt.Sprintf("Artifact processing exhausted %d attempts", r.maxAttempts),
					CompletedAt: nowISO,
				}
				return out, nil
			}
			out := *current
			out.Status = "processing"
			out.Attempt = current.Attempt + 1
			out.UpdatedAt = nowISO
			out.Lease = &ArtifactLease{
				WorkerID:  workerID,
				TokenHash: tokenHash(token),
				ExpiresAt: now.Add(r.leaseTTL).Format(time.RFC3339Nano),
			}
			out.Staged = &ArtifactStaged{Pages: []ArtifactOutputObject{}}
			out.Result = nil
			out.Failure = nil
			return out, nil
		})
		if errors.Is(err, errNotClaimable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if job.Status != "processing" {
			continue
		}
		return &ArtifactClaim{Job: job, LeaseToken: token}, nil
	}
	return nil, nil
}

func (r *Registry) AssertLease(ctx context.Context, artifactID, workerID, token string) (*ArtifactJob, error) {
	job, err := r.store.Get(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	if !leaseIsActive(job, workerID, token, r.now().UTC()) {
		return nil, &ConflictError{Message: InvalidLeaseMessage}
	}
	return job, nil
}

func (r *Registry) RenewLease(ctx context.Context, artifactID, workerID, token string) (ArtifactJob, error) {
	now := r.now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	return r.store.Transact(ctx, artifactID, func(current *ArtifactJob) (ArtifactJob, error) {
		if !leaseIsActive(current, workerID, token, now) {
			return ArtifactJob{}, &ConflictError{Message: InvalidLeaseMessage}
		}
		out := *current
		lease := *current.Lease
		lease.ExpiresAt = now.Add(r.leaseTTL).Format(time.RFC3339Nano)
		out.Lease = &lease
		out.UpdatedAt = nowISO
		return out, nil
	})
}

func (r *Registry) StageOutput(ctx context.Context, artifactID, workerID, token string, output ArtifactOutputObject) (ArtifactJob, error) {
	if err := AssertOutputMetadata(artifactID, output); err != nil {
		return ArtifactJob{}, err
	}
	now := r.now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	return r.store.Transact(ctx, artifactID, func(current *ArtifactJob) (ArtifactJob, error) {
		if !leaseIsActive(current, workerID, token, now) {
			return ArtifactJob{}, &ConflictError{Message: InvalidLeaseMessage}
		}
		expectedPath := fmt.Sprintf("chat-artifacts/%s/attempts/%d/markdown.md", artifactID, current.Attempt)
		if output.Kind == "page" {
			expectedPath = fmt.Sprintf("chat-artifacts/%s/attempts/%d/pages/%d.webp", artifactID, current.Attempt, output.PageNumber)
		}
		if output.ObjectPath != expectedPath {
			return ArtifactJob{}, &ConflictError{Message: "artifact output attempt fence mismatch"}
		}
		staged := ArtifactStaged{Pages: []ArtifactOutputObject{}}
		if current.Staged != nil {
			staged.Markdown = current.Staged.Markdown
			staged.Pages = append(staged.Pages, current.Staged.Pages...)
		}
		if output.Kind == "markdown" {
			if staged.Markdown != nil && staged.Markdown.SHA256 != output.SHA256 {
				return ArtifactJob{}, &ConflictError{Message: "artifact Markdown output changed during one lease"}
			}
			md := output
			staged.Markdown = &md
			out := *current
			out.UpdatedAt = nowISO
			out.Staged = &staged
			return out, nil
		}
		for _, page := range staged.Pages {
			if page.PageNumber == output.PageNumber {
				if page.SHA256 != output.SHA256 {
					return ArtifactJob{}, &ConflictError{Message: "artifact page output changed during one lease"}
				}
				out := *current
				out.UpdatedAt = nowISO
				out.Staged = &staged
				return out, nil
			}
		}
		staged.Pages = append(staged.Pages, output)
		sort.Slice(staged.Pages, func(i, j int) bool {
			return staged.Pages[i].PageNumber < staged.Pages[j].PageNumber
		})
		out := *current
		out.UpdatedAt = nowISO
		out.Staged = &staged
		return out, nil
	})
}

func (r *Registry) VerifySource(ctx context.Context, artifactID, workerID, token string, src VerifiedArtifactSource) (ArtifactJob, error) {
	if !SHA256HexRe.MatchString(src.SHA256) {
		return ArtifactJob{}, &ContractError{Message: "artifact source checksum is invalid"}
	}
	if src.ByteLength < 1 {
		return ArtifactJob{}, &ContractError{Message: "artifact source length is invalid"}
	}
	now := r.now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	return r.store.Transact(ctx, artifactID, func(current *ArtifactJob) (ArtifactJob, error) {
		if !leaseIsActive(current, workerID, token, now) {
			return ArtifactJob{}, &ConflictError{Message: InvalidLeaseMessage}
		}
		if src.ByteLength != current.Request.ByteLength {
			return ArtifactJob{}, &ConflictError{Message: "artifact source length does not match Mattermost metadata"}
		}
		if current.Source != nil && current.Source.SHA256 != src.SHA256 {
			return ArtifactJob{}, &ConflictError{Message: "artifact source checksum changed across attempts"}
		}
		out := *current
		out.UpdatedAt = nowISO
		out.Source = &ArtifactSource{
			SHA256:     src.SHA256,
			ByteLength: src.ByteLength,
			VerifiedAt: nowISO,
		}
		return out, nil
	})
}

func (r *Registry) Complete(ctx context.Context, artifactID, workerID, token string, completion ArtifactCompletion) (ArtifactJob, error) {
	now := r.now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	return r.store.Transact(ctx, artifactID, func(current *ArtifactJob) (ArtifactJob, error) {
		if !leaseIsActive(current, workerID, token, now) {
			return ArtifactJob{}, &ConflictError{Message: InvalidLeaseMessage}
		}
		completion.CompletedAt = nowISO
		return CompleteArtifactJob(*current, completion)
	})
}
