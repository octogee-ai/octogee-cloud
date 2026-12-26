package platformstate

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

type StoreOptions struct {
	Pool      *pgxpool.Pool
	Schema    string
	Retry     RetryPolicy
	Encryptor secretstore.Encryptor
}

type Store struct {
	pool              *pgxpool.Pool
	schema            string
	schemaIdent       string
	retry             RetryPolicy
	encryptor         secretstore.Encryptor
	Users             *UsersRepo
	UserAccounts      *UserAccountsRepo
	AgentStores       *AgentStoresRepo
	ScheduleTransfers *ScheduleTransfersRepo
	Gateways          *GatewaysRepo
	SleepState        *SleepStateRepo
	FleetRegistry     *FleetRegistryRepo
	ControllerState   *ControllerStateRepo
	MigrationTasks    *MigrationTasksRepo
	Journal           *JournalRepo
	Workspaces        *WorkspacesRepo
	Config            *ConfigRepo
	Secrets           *SecretsRepo
	Access            *AccessRepo
	ChannelIdentities *ChannelIdentitiesRepo
	Jobs              *JobsRepo
}

func NewStore(opts StoreOptions) *Store {
	schema := opts.Schema
	if schema == "" {
		schema = DefaultSchema
	}
	retry := opts.Retry
	if retry.BaseDelay <= 0 {
		retry = DefaultRetryPolicy()
	}
	session := NewDirectSession(opts.Pool, schema, retry)
	return newStoreWithSession(opts.Pool, schema, pgx.Identifier{schema}.Sanitize(), retry, opts.Encryptor, session)
}

func newStoreWithSession(pool *pgxpool.Pool, schema, schemaIdent string, retry RetryPolicy, encryptor secretstore.Encryptor, session Session) *Store {
	return &Store{
		pool:              pool,
		schema:            schema,
		schemaIdent:       schemaIdent,
		retry:             retry,
		encryptor:         encryptor,
		Users:             &UsersRepo{session: session},
		UserAccounts:      &UserAccountsRepo{session: session},
		AgentStores:       &AgentStoresRepo{session: session},
		ScheduleTransfers: &ScheduleTransfersRepo{session: session},
		Gateways:          &GatewaysRepo{session: session},
		SleepState:        &SleepStateRepo{session: session},
		FleetRegistry:     &FleetRegistryRepo{session: session},
		ControllerState:   &ControllerStateRepo{session: session},
		MigrationTasks:    &MigrationTasksRepo{session: session},
		Journal:           &JournalRepo{session: session},
		Workspaces:        &WorkspacesRepo{session: session},
		Config:            &ConfigRepo{session: session},
		Secrets:           &SecretsRepo{session: session, encryptor: encryptor},
		Access:            &AccessRepo{session: session},
		ChannelIdentities: &ChannelIdentitiesRepo{session: session},
		Jobs:              &JobsRepo{session: session},
	}
}

func (s *Store) Pool() *pgxpool.Pool {
	return s.pool
}

func (s *Store) Schema() string {
	return s.schema
}

func (s *Store) Transaction(ctx context.Context, opts TransactionOptions, fn func(txStore *Store) error) error {
	return WithTransaction(ctx, s.pool, s.schemaIdent, s.retry, opts, func(session Session) error {
		txStore := newStoreWithSession(s.pool, s.schema, s.schemaIdent, s.retry, s.encryptor, session)
		return fn(txStore)
	})
}

func (s *Store) Watch(ctx context.Context, req WatchRequest, opts WatchOptions) (*WatchSubscription, error) {
	return Watch(ctx, s.pool, s.schema, req, opts)
}

func (s *Store) SweepExpired(ctx context.Context, nowMs int64, limit int) (ExpirySweepResult, error) {
	return SweepExpired(ctx, s.pool, s.schema, nowMs, limit)
}

func (s *Store) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}
