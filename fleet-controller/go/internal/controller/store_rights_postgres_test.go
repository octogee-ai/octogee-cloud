package controller

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func TestPostgresStoreRightsChangesWaitForEachOther(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	catalog, err := migration.LoadCatalog("../../../../core/src/agent-store-routines.json")
	if err != nil {
		t.Fatal(err)
	}
	current := func() error { return nil }
	issue := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error {
		return s.issue(ctx, tx, "fixture", current)
	}
	revoke := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error { return s.revoke(ctx, tx, current) }
	erase := func(ctx context.Context, tx pgx.Tx, s gatewayStore) error {
		return catalog.EraseBoundSchemas(ctx, tx, migration.ErasureCustody{
			UID: s.uid, Slug: s.uid, Owner: s.binding().Owner, AssertCurrent: current,
			AssertStopped: func([]migration.ErasureTarget) ([]string, error) { return nil, errors.New("the account has no store") },
			Bind:          func(targets []migration.ErasureTarget) ([]migration.ErasureTarget, error) { return targets, nil },
		})
	}
	type change struct {
		shared bool
		before []func(context.Context, pgx.Tx, gatewayStore) error
		run    func(context.Context, pgx.Tx, gatewayStore) error
	}
	created := change{shared: true, run: issue}
	retired := change{shared: true, run: revoke}
	retired.before = append(retired.before, issue)
	erased := change{run: erase}
	erased.before = append(erased.before, issue, revoke)

	for name, tc := range map[string]struct{ first, second change }{
		"a gateway is created while another retires":             {retired, created},
		"a gateway retires while another is created":             {created, retired},
		"two gateways retire":                                    {retired, retired},
		"a gateway is created while an account is erased":        {erased, created},
		"an account is erased while a gateway is created":        {created, erased},
		"an account is erased while another account is erased":   {erased, erased},
		"a gateway retires while an unrelated account is erased": {erased, retired},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			connect := func() *pgx.Conn {
				conn, err := connectAgentStore(ctx, dsn)
				check(err)
				t.Cleanup(func() { _ = conn.Close(context.Background()) })
				return conn
			}
			watcher, one, two := connect(), connect(), connect()
			store := func(c change) gatewayStore {
				suffix := fixtureSuffix()
				s := gatewayStore{id: "rights-" + suffix, scope: watcher.Config().Database, owner: "shared"}
				if !c.shared {
					s.uid = "rights-" + suffix
					s.owner = "builder:" + s.uid
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					if err := dropStoreRoles(ctx, watcher, s.login(), s.binding().Owner); err != nil {
						t.Error(err)
					}
				})
				for _, step := range c.before {
					check(pgx.BeginFunc(ctx, watcher, func(tx pgx.Tx) error { return step(ctx, tx, s) }))
				}
				return s
			}
			first, second := store(tc.first), store(tc.second)

			open, err := one.Begin(ctx)
			check(err)
			defer open.Rollback(context.Background())
			check(tc.first.run(ctx, open, first))
			done, finished := make(chan error, 1), make(chan struct{})
			defer func() { cancel(); <-finished }()
			go func() {
				defer close(finished)
				done <- pgx.BeginFunc(ctx, two, func(tx pgx.Tx) error { return tc.second.run(ctx, tx, second) })
			}()
			for waiting := false; !waiting; {
				select {
				case err := <-done:
					t.Fatalf("the second change did not overlap the first: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
				check(watcher.QueryRow(ctx, "SELECT $2::int = ANY(pg_blocking_pids($1::int))", two.PgConn().PID(), one.PgConn().PID()).Scan(&waiting))
			}
			check(open.Commit(ctx))
			check(<-done)
		})
	}
}

func dropStoreRoles(ctx context.Context, db *pgx.Conn, roles ...string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := migration.LockSharedCatalog(ctx, tx); err != nil {
			return err
		}
		database := pgx.Identifier{db.Config().Database}.Sanitize()
		for _, name := range roles {
			var exists bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_roles WHERE rolname=$1)", name).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				continue
			}
			role := pgx.Identifier{name}.Sanitize()
			if _, err := tx.Exec(ctx, "REVOKE ALL ON DATABASE "+database+" FROM "+role+"; DROP ROLE "+role); err != nil {
				return err
			}
		}
		return nil
	})
}

// A queued credential refresh must recheck ownership after retirement commits.
// The other slot's connection and the retired slot's schema must both survive.
func TestPostgresRetirementRacesQueuedRefresh(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL fixture unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	connect := func(config *pgx.ConnConfig) *pgx.Conn {
		c, err := pgx.ConnectConfig(ctx, config)
		check(err)
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	config, err := agentStoreConfig(dsn)
	check(err)
	db, issuer, watch := connect(config), connect(config), connect(config)
	current := func() error { return nil }
	openSlot := func(uid string) (gatewayStore, *pgx.Conn) {
		t.Helper()
		s := gatewayStore{id: "retire-" + fixtureSuffix(), scope: config.Database, owner: "shared"}
		if uid != "" {
			s.uid = uid
			s.owner = "builder:" + uid
		}
		const password = "synthetic-test-only"
		check(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return s.issue(ctx, tx, password, current) }))
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			roles := []string{s.login()}
			if uid == "" {
				roles = append(roles, s.binding().Owner)
			}
			if err := dropStoreRoles(cleanup, db, roles...); err != nil {
				t.Error(err)
			}
		})
		login := config.Copy()
		login.User, login.Password = s.login(), password
		return s, connect(login)
	}
	uid := "sibling-" + fixtureSuffix()
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if err := dropStoreRoles(cleanup, db, storeRole("builder", config.Database+":"+uid)); err != nil {
			t.Error(err)
		}
	})
	first, originalSession := openSlot(uid)
	sibling, siblingSession := openSlot(uid)
	if first.binding().Owner != sibling.binding().Owner || first.login() == sibling.login() {
		t.Fatal("expected distinct logins for one builder")
	}
	check(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return first.revoke(ctx, tx, current) }))
	if originalSession.Ping(ctx) == nil {
		t.Fatal("retired builder login survived")
	}
	check(siblingSession.Ping(ctx))
	target, active := openSlot("")
	_, neighbour := openSlot("")
	schema := "retire_" + fixtureSuffix()
	_, err = active.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	check(err)
	t.Cleanup(func() {
		if _, err := db.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
			t.Error(err)
		}
	})
	var oid uint32
	check(db.QueryRow(ctx, "SELECT oid FROM pg_namespace WHERE nspname=$1", schema).Scan(&oid))

	grant := func() string {
		t.Helper()
		var options string
		check(db.QueryRow(ctx, `SELECT concat_ws(':',m.grantor,m.admin_option,m.inherit_option,m.set_option)
 FROM pg_auth_members m JOIN pg_roles l ON l.oid=m.member JOIN pg_roles o ON o.oid=m.roleid
 WHERE l.rolname=$1 AND o.rolname=$2`, target.login(), target.binding().Owner).Scan(&options))
		return options
	}
	// The gateway is also a granted role. Preserve all grantees and their
	// options, independently of the login's own membership in its owner role.
	grantees := func() string {
		t.Helper()
		var rows string
		check(db.QueryRow(ctx, `SELECT coalesce(string_agg(concat_ws(':',m.member,m.grantor,m.admin_option,m.inherit_option,m.set_option),',' ORDER BY m.member,m.grantor),'')
 FROM pg_auth_members m JOIN pg_roles r ON r.oid=m.roleid WHERE r.rolname=$1`, target.login()).Scan(&rows))
		return rows
	}
	before := grantees()
	if before == "" {
		t.Fatal("fixture must grant the gateway role to the issuing role")
	}
	original := grant()
	lost := errors.New("claim retired")
	// A claim loss after NOLOGIN rolls back database rights. Session
	// termination is external to the transaction, so reconnect for the retry.
	checks := 0
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return target.revoke(ctx, tx, func() error {
			checks++
			if checks == 2 {
				return lost
			}
			return nil
		})
	})
	if !errors.Is(err, lost) {
		t.Fatalf("revocation committed without authority: %v", err)
	}
	login := config.Copy()
	login.User, login.Password = target.login(), "synthetic-test-only"
	active = connect(login)
	if grant() != original {
		t.Fatal("rollback changed direct grant")
	}
	retiring, err := db.Begin(ctx)
	check(err)
	defer retiring.Rollback(context.Background())
	// A second client becomes active after the transaction opens. Verify
	// the committed state independently of either connection's local state.
	second := connect(login)
	check(target.revoke(ctx, retiring, current))
	if active.Ping(ctx) == nil {
		t.Fatal("retired session survived")
	}
	check(neighbour.Ping(ctx))

	var expired atomic.Bool
	done := make(chan error, 1)
	pid := issuer.PgConn().PID()
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	go func() {
		defer close(finished)
		done <- pgx.BeginFunc(ctx, issuer, func(tx pgx.Tx) error {
			return target.issue(ctx, tx, "replacement", func() error {
				if expired.Load() {
					return lost
				}
				return nil
			})
		})
	}()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("refresh bypassed retirement lock: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		check(watch.QueryRow(ctx, "SELECT $2::int = ANY(pg_blocking_pids($1::int))", pid, db.PgConn().PID()).Scan(&waiting))
	}
	expired.Store(true)
	check(retiring.Commit(ctx))
	if second.Ping(ctx) == nil {
		t.Fatal("second session survived retirement")
	}
	check(neighbour.Ping(ctx))
	if err := <-done; !errors.Is(err, lost) {
		t.Fatalf("queued refresh: %v", err)
	}
	assertRetired := func() {
		t.Helper()
		var intact bool
		check(db.QueryRow(ctx, `SELECT NOT l.rolcanlogin AND n.nspowner=o.oid
 AND NOT EXISTS (SELECT FROM pg_stat_activity WHERE usesysid=l.oid)
 FROM pg_roles l, pg_roles o, pg_namespace n WHERE l.rolname=$1 AND o.rolname=$2 AND n.oid=$3`, target.login(), target.binding().Owner, oid).Scan(&intact))
		if !intact || grant() != original {
			t.Fatal("retired login still enabled, connected, or schema ownership changed")
		}
	}
	assertRetired()
	// Losing the claim at commit must roll back the login change too.
	checks = 0
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return target.issue(ctx, tx, "replacement", func() error {
			checks++
			if checks == 2 {
				return lost
			}
			return nil
		})
	})
	if !errors.Is(err, lost) {
		t.Fatalf("stale commit: %v", err)
	}
	assertRetired()
	retire := func(slot gatewayStore) {
		t.Helper()
		check(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return slot.revoke(ctx, tx, current) }))
	}
	retire(target)
	retire(gatewayStore{id: "absent-" + fixtureSuffix(), scope: config.Database, owner: "shared"})
	if grantees() != before {
		t.Fatal("retirement changed gateway role grantees or grant options")
	}
	assertRetired()
}

// Sessions can reconnect until the disabled login commits, and can hold their
// own role row. Neither may leave a retired gateway connected or enabled.
func TestPostgresRetirementEndsEverySession(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL fixture unavailable")
	}
	config, err := agentStoreConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	const password = "synthetic-test-only"
	current := func() error { return nil }
	stale := errors.New("stale retirement")
	type fixture struct {
		ctx     context.Context
		db      *pgx.Conn
		slot    gatewayStore
		connect func() (*pgx.Conn, error)
	}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	member := func(t *testing.T, f fixture) (member bool) {
		t.Helper()
		check(t, f.db.QueryRow(f.ctx, "SELECT pg_has_role($1::name, $2::name, 'MEMBER')", f.slot.login(), f.slot.binding().Owner).Scan(&member))
		return member
	}
	retired := func(t *testing.T, f fixture) {
		t.Helper()
		var enabled, connected bool
		check(t, f.db.QueryRow(f.ctx, `SELECT rolcanlogin, EXISTS (SELECT FROM pg_stat_activity WHERE usesysid=r.oid)
 FROM pg_roles r WHERE rolname=$1`, f.slot.login()).Scan(&enabled, &connected))
		if enabled || connected || member(t, f) {
			t.Fatalf("after retirement: login enabled %v, connected %v, owner member %v", enabled, connected, member(t, f))
		}
	}
	starting := func(t *testing.T, f fixture, lost bool) {
		// PostgreSQL locks the database after it accepts a login and before
		// it lists the session. A rename waits on this fixture's own
		// connection, so it holds that lock and can never succeed.
		super := config.Copy()
		super.User, super.Password, super.Database = "postgres", os.Getenv("POSTGRES_PASSWORD"), "postgres"
		gate, err := pgx.ConnectConfig(f.ctx, super)
		check(t, err)
		defer gate.Close(context.Background())
		await := func(granted bool) error {
			for held := false; !held; time.Sleep(10 * time.Millisecond) {
				if err := f.db.QueryRow(f.ctx, `SELECT EXISTS(SELECT FROM pg_locks l JOIN pg_database d ON d.oid=l.objid
 WHERE d.datname=current_database() AND l.classid='pg_database'::regclass AND l.granted=$1
 AND l.mode=CASE WHEN $1 THEN 'AccessExclusiveLock' ELSE 'RowExclusiveLock' END)`, granted).Scan(&held); err != nil {
					return err
				}
			}
			return nil
		}
		connected, renamed := make(chan error, 1), make(chan error, 1)
		var late, listed *pgx.Conn
		calls := 0
		var released atomic.Bool
		enabled := make(chan error, 1)
		err = f.slot.retire(f.ctx, func() (err error) {
			if calls++; calls != 2 {
				if lost && released.Load() {
					return stale
				}
				return nil
			}
			if listed, err = f.connect(); err != nil {
				return err
			}
			go func() {
				_, err := gate.Exec(f.ctx, "ALTER DATABASE "+pgx.Identifier{config.Database}.Sanitize()+" RENAME TO unreachable")
				renamed <- err
			}()
			if err := await(true); err != nil {
				return err
			}
			go func() {
				var err error
				late, err = f.connect()
				connected <- err
			}()
			if err := await(false); err != nil {
				return err
			}
			go func() {
				time.Sleep(500 * time.Millisecond)
				// A pending startup must not protect a session already listed.
				for listed.Ping(f.ctx) == nil {
					time.Sleep(20 * time.Millisecond)
				}
				_, err := f.db.Exec(f.ctx, "SET lock_timeout='300ms'; ALTER ROLE "+pgx.Identifier{f.slot.login()}.Sanitize()+" LOGIN")
				enabled <- err
				released.Store(true)
				_ = gate.PgConn().CancelRequest(f.ctx)
			}()
			return nil
		})
		if <-enabled == nil {
			t.Error("the login was enabled again during retirement")
		}
		if err := <-renamed; err == nil {
			t.Fatal("expected the rename to be canceled")
		}
		lateErr := <-connected
		if lost {
			if !errors.Is(err, stale) {
				t.Fatalf("retired without the claim: %v", err)
			}
			check(t, lateErr)
			check(t, late.Ping(f.ctx))
			return
		}
		check(t, err)
		if lateErr == nil && late.Ping(f.ctx) == nil {
			t.Fatal("a connection accepted before retirement outlived it")
		}
		retired(t, f)
	}
	for name, run := range map[string]func(*testing.T, fixture){
		"while a session holds its own role row": func(t *testing.T, f fixture) {
			held, err := f.connect()
			check(t, err)
			_, err = held.Exec(f.ctx, "SET ROLE NONE; BEGIN; ALTER ROLE CURRENT_USER PASSWORD 'changed-by-the-gateway'")
			check(t, err)
			check(t, f.slot.retire(f.ctx, current))
			retired(t, f)
		},
		"while a pool reconnects continuously": func(t *testing.T, f fixture) {
			ctx, stop := context.WithCancel(f.ctx)
			first, finished := make(chan error, 1), make(chan struct{})
			defer func() { stop(); <-finished }()
			go func() {
				defer close(finished)
				for n := 0; ctx.Err() == nil; n++ {
					conn, err := f.connect()
					if n == 0 {
						first <- err
					}
					if err != nil {
						return
					}
					_, _ = conn.Exec(ctx, "SELECT pg_sleep(60)")
				}
			}()
			check(t, <-first)
			check(t, f.slot.retire(f.ctx, current))
			retired(t, f)
		},
		"unless the claim is lost before the final drain": func(t *testing.T, f fixture) {
			var survivor *pgx.Conn
			calls := 0
			err := f.slot.retire(f.ctx, func() (err error) {
				calls++
				if calls == 2 {
					survivor, err = f.connect()
				} else if calls > 2 {
					err = stale
				}
				return err
			})
			if !errors.Is(err, stale) || survivor == nil {
				t.Fatalf("lost authority: %v", err)
			}
			check(t, survivor.Ping(f.ctx))
			if !member(t, f) {
				t.Fatal("the next home could claim the store beside a connected gateway")
			}
			check(t, f.slot.retire(f.ctx, current))
			retired(t, f)
		},
		"before a queued issuer enables the login again": func(t *testing.T, f fixture) {
			issuer, err := pgx.ConnectConfig(f.ctx, config)
			check(t, err)
			defer issuer.Close(context.Background())
			issued := make(chan error, 1)
			var survivor *pgx.Conn
			calls := 0
			check(t, f.slot.retire(f.ctx, func() (err error) {
				if calls++; calls != 2 {
					return nil
				}
				if survivor, err = f.connect(); err != nil {
					return err
				}
				go func() {
					issued <- pgx.BeginFunc(f.ctx, issuer, func(tx pgx.Tx) error { return f.slot.issue(f.ctx, tx, password, current) })
				}()
				for waiting := false; !waiting && err == nil; time.Sleep(10 * time.Millisecond) {
					err = f.db.QueryRow(f.ctx, "SELECT cardinality(pg_blocking_pids($1::int)) > 0", issuer.PgConn().PID()).Scan(&waiting)
				}
				return err
			}))
			check(t, <-issued)
			if survivor.Ping(f.ctx) == nil {
				t.Fatal("an old session kept access beside the replacement login")
			}
			replacement, err := f.connect()
			check(t, err)
			check(t, replacement.Ping(f.ctx))
		},
		"while a connection is still starting":              func(t *testing.T, f fixture) { starting(t, f, false) },
		"unless the claim is lost before a late connection": func(t *testing.T, f fixture) { starting(t, f, true) },
		"unless a dropped login leaves a session connected": func(t *testing.T, f fixture) {
			survivor, err := f.connect()
			check(t, err)
			check(t, dropStoreRoles(f.ctx, f.db, f.slot.login()))
			if err := f.slot.retire(f.ctx, current); err == nil {
				t.Fatal("reported a connected gateway as retired")
			}
			check(t, survivor.Close(f.ctx))
			check(t, f.slot.retire(f.ctx, current))
		},
		"unless the login is recreated beside an old session": func(t *testing.T, f fixture) {
			var survivor *pgx.Conn
			calls := 0
			if err := f.slot.retire(f.ctx, func() (err error) {
				switch calls++; calls {
				case 2:
					survivor, err = f.connect()
				case 3:
					if err = dropStoreRoles(f.ctx, f.db, f.slot.login()); err == nil {
						_, err = f.db.Exec(f.ctx, "CREATE ROLE "+pgx.Identifier{f.slot.login()}.Sanitize()+" LOGIN")
					}
				}
				return err
			}); err == nil {
				t.Fatal("retired a replacement login in place of a connected gateway")
			}
			check(t, survivor.Ping(f.ctx))
			var enabled bool
			check(t, f.db.QueryRow(f.ctx, "SELECT rolcanlogin FROM pg_roles WHERE rolname=$1", f.slot.login()).Scan(&enabled))
			if !enabled {
				t.Fatal("disabled a replacement login")
			}
			if err := f.slot.retire(f.ctx, current); err == nil {
				t.Fatal("a retry retired the replacement beside a connected gateway")
			}
			check(t, survivor.Close(f.ctx))
			check(t, f.slot.retire(f.ctx, current))
		},
		"when the login is dropped before the final drain": func(t *testing.T, f fixture) {
			calls := 0
			err := f.slot.retire(f.ctx, func() error {
				switch calls++; calls {
				case 3:
					return dropStoreRoles(f.ctx, f.db, f.slot.login())
				case 4:
					return stale
				}
				return nil
			})
			if !errors.Is(err, stale) {
				t.Fatalf("a dropped login skipped the claim: %v", err)
			}
			check(t, f.slot.retire(f.ctx, current))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			t.Cleanup(cancel)
			db, err := pgx.ConnectConfig(ctx, config)
			check(t, err)
			uid := "drain-" + fixtureSuffix()
			f := fixture{ctx: ctx, db: db, slot: gatewayStore{id: uid, uid: uid, scope: config.Database, owner: "builder:" + uid, admin: dsn}}
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				defer db.Close(cleanup)
				if err := dropStoreRoles(cleanup, db, f.slot.login(), f.slot.binding().Owner); err != nil {
					t.Error(err)
				}
			})
			f.connect = func() (*pgx.Conn, error) {
				login := config.Copy()
				login.User, login.Password = f.slot.login(), password
				conn, err := pgx.ConnectConfig(ctx, login)
				if err == nil {
					t.Cleanup(func() { _ = conn.Close(context.Background()) })
				}
				return conn, err
			}
			check(t, pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return f.slot.issue(ctx, tx, password, current) }))
			run(t, f)
		})
	}
}
