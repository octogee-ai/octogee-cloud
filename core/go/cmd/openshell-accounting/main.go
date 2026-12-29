// Command openshell-accounting runs one operator request on a private TEST
// ledger. It has no listener, remote database transport or background job.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

type request struct {
	policy service.AuditPolicy
	usage.Query
	Report     jsontext.Value       `json:"report"`
	Generation *int64               `json:"expectedGeneration"`
	Op         string               `json:"op"`
	Expected   *int                 `json:"expectedRevision"`
	Proofs     []service.ClockProof `json:"proofs"`
	KeepDays   int                  `json:"keepDays"`
	Lookback   int                  `json:"lookbackDays"`
}

func decode(input io.Reader) (request, error) {
	var r request
	// This one-shot process exits on a read deadline, including when the
	// caller leaves a pipe open. Even a blocking stdin must not delay exit.
	type result struct {
		request request
		err     error
	}
	done := make(chan result, 1)
	go func() {
		var decoded request
		const limit = 4 << 20
		b, err := io.ReadAll(io.LimitReader(input, limit+1))
		// Count before expanding tiny JSON objects into a large slice.
		count := 0
		bound := jsonv2.UnmarshalFromFunc(func(_ *jsontext.Decoder, _ *service.ClockProof) error {
			count++
			if count > service.MaxClockProofs {
				return pool.ErrInvalid
			}
			return errors.ErrUnsupported // use the default strict decoder
		})
		if err != nil || len(b) > limit || jsonv2.Unmarshal(b, &decoded, jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(bound)) != nil {
			err = pool.ErrInvalid
		}
		done <- result{decoded, err}
	}()
	select {
	case <-time.After(time.Minute):
		return r, context.DeadlineExceeded
	case read := <-done:
		if read.err != nil || read.request.Environment != "test" {
			return r, pool.ErrInvalid
		}
		r = read.request
	}
	manual := r.Op == "refresh" || r.Op == "reindex"
	comparison := r.Op == "verify" || r.Op == "preview"
	if comparison != (r.Report != nil) ||
		!manual && r.Expected != nil || !manual && r.Op != "reconcile" && !comparison && r.Proofs != nil ||
		r.Op != "reconcile" && r.Op != "monitor" && r.Lookback != 0 ||
		r.Op != "prune" && (r.KeepDays != 0 || r.Generation != nil) {
		return r, pool.ErrInvalid
	}
	switch r.Op {
	case "install":
		if r.Query != (usage.Query{Environment: "test"}) {
			return r, pool.ErrInvalid
		}
	case "refresh", "reindex":
		if r.Expected == nil || r.Op == "reindex" && (*r.Expected < 1 || *r.Expected > 64) {
			return r, pool.ErrInvalid
		}
	case "reconcile", "monitor":
		if r.FromMS != 0 || r.ToMS != 0 || r.Lookback < 1 || r.Lookback > 3 || r.TenantID == "" || r.BuilderID == "" {
			return r, pool.ErrInvalid
		}
	case "verify", "preview":
		if len(r.Proofs) == 0 || r.Report.Kind() != '{' {
			return r, pool.ErrInvalid
		}
	case "read", "history":
	case "retention":
		if r.FromMS != 0 || r.ToMS != 0 {
			return r, pool.ErrInvalid
		}
	case "prune":
		if r.FromMS != 0 || r.ToMS != 0 || r.KeepDays == 0 || r.Generation == nil {
			return r, pool.ErrInvalid
		}
	default:
		return r, pool.ErrInvalid
	}
	return r, nil
}

// Format uses the shortest string escapes by default. Reorder object
// keys too, without rounding integers or filling in omitted fields.
func compareReport(raw jsontext.Value, witnessed service.WitnessedReport) (any, error) {
	encoded, err := jsonv2.Marshal(witnessed.Report)
	check := jsontext.Value(encoded)
	order := jsontext.ReorderRawObjects(true)
	if err != nil || raw.Format(order) != nil || check.Format(order) != nil || !bytes.Equal(raw, check) {
		return nil, pool.ErrConflict
	}
	ms := witnessed.Report.BuilderMS
	return struct {
		service.WitnessedReport
		BuilderSeconds string `json:"builderSeconds"`
		Provisional    bool   `json:"provisional"`
	}{witnessed, fmt.Sprintf("%d.%03d", ms/1000, ms%1000), true}, nil
}

func run(ctx context.Context, r request) (any, error) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		return nil, pool.ErrInvalid
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil || !filepath.IsAbs(cfg.ConnConfig.Host) || len(cfg.ConnConfig.Fallbacks) > 0 || cfg.ConnConfig.Database == "" {
		return nil, pool.ErrInvalid
	}
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "unix" {
			return nil, pool.ErrInvalid
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	a := service.UsageArchive{DB: db}
	switch r.Op {
	case "install":
		return "installed", a.Install(ctx)
	case "read", "history":
		return a.Read(ctx, r.Query, r.Op == "history")
	case "monitor":
		return a.Monitor(ctx, r.TenantID, r.BuilderID, r.Lookback)
	case "retention":
		return a.Retention(ctx, r.TenantID, r.BuilderID)
	case "prune":
		return a.Prune(ctx, r.TenantID, r.BuilderID, r.KeepDays, *r.Generation)
	default:
		key, err := hex.DecodeString(os.Getenv("OCTOGEE_TEST_CLOCK_PUBLIC_KEY"))
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, pool.ErrInvalid
		}
		a.Authority = key
		if r.Op == "preview" {
			preview, err := a.PreviewAudit(ctx, r.Query, r.Proofs, r.policy)
			if err != nil {
				return nil, err
			}
			if _, err = compareReport(r.Report, preview.WitnessedReport); err != nil {
				return nil, err
			}
			return preview, nil
		}
		if r.Op == "verify" {
			witnessed, err := a.WitnessReport(ctx, r.Query, r.Proofs)
			if err != nil {
				return nil, err
			}
			return compareReport(r.Report, witnessed)
		}
		if r.Op == "reconcile" {
			return a.ReconcileDays(ctx, r.TenantID, r.BuilderID, r.Lookback, r.Proofs)
		}
		if r.Op == "reindex" {
			return "indexed", a.Reindex(ctx, r.Query, *r.Expected, r.Proofs)
		}
		return a.Refresh(ctx, r.Query, *r.Expected, r.Proofs)
	}
}

// A scheduled process accepts exactly one operation. A rotated job file
// can never request DDL, manual correction or irreversible retention.
func invocation(input io.Reader, args []string) (request, error) {
	r, err := decode(input)
	if err != nil {
		return r, err
	}
	if r.Op == "reconcile" {
		if len(args) != 1 || args[0] != "--scheduled" || os.Getenv("OCTOGEE_TEST_ACCOUNTING_SCHEDULE") != "enabled" {
			return request{}, pool.ErrInvalid
		}
	} else if len(args) != 0 {
		return request{}, pool.ErrInvalid
	}
	if r.Op == "preview" {
		// The reporter supplies no mapping or retention instructions.
		raw := os.Getenv("OCTOGEE_TEST_AUDIT_POLICY")
		if len(raw) > 4096 || jsonv2.Unmarshal([]byte(raw), &r.policy, jsonv2.RejectUnknownMembers(true)) != nil {
			return request{}, pool.ErrInvalid
		}
	}
	return r, nil
}

func main() {
	r, err := invocation(os.Stdin, os.Args[1:])
	if err == nil {
		budget := time.Minute
		if r.Op == "reconcile" {
			budget = 130 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		var result any
		result, err = run(ctx, r)
		cancel()
		if err == nil && json.NewEncoder(os.Stdout).Encode(result) == nil {
			if status, ok := result.(service.ReconciliationStatus); ok && status.State != "healthy" {
				// A completed job may still have unresolved days. Distinguish
				// attention from an operational error without logging IDs.
				os.Exit(2)
			}
			return
		}
	}
	// Never echo the DSN, clock evidence, database errors or request.
	message := "accounting request failed, check retained history before retrying"
	for _, safe := range []error{pool.ErrInvalid, pool.ErrConflict, pool.ErrStale, service.ErrReportLimit} {
		if errors.Is(err, safe) {
			message = safe.Error()
		}
	}
	fmt.Fprintln(os.Stderr, message)
	os.Exit(1)
}
