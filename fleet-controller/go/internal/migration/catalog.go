package migration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type TrustedCatalog struct {
	SourceSHA   string              `json:"sourceSha"`
	Family      string              `json:"family,omitempty"`
	Routines    map[string][]string `json:"routines"`
	Triggers    map[string][]string `json:"triggers"`
	Expressions map[string][]string `json:"expressions"`
}

func LoadCatalog(file string) (TrustedCatalog, error) {
	return loadCatalog(file, "", "")
}

// State schemas contain no approved routines or triggers. They are qualified
// separately and can never supply a fallback for an agent expression.
func loadCatalog(file, family, pin string) (TrustedCatalog, error) {
	var out TrustedCatalog
	raw, err := os.ReadFile(file)
	if err != nil {
		return out, err
	}
	if json.Unmarshal(raw, &out) != nil || !out.complete(family) || family == "state" && pin != out.SourceSHA {
		return TrustedCatalog{}, errors.New("missing native schema catalog")
	}
	return out, nil
}

func (c TrustedCatalog) complete(family string) bool {
	if !commitSHA.MatchString(c.SourceSHA) || c.Family != family || len(c.Expressions) == 0 {
		return false
	}
	if family == "state" {
		return c.Routines != nil && c.Triggers != nil && len(c.Routines) == 0 && len(c.Triggers) == 0
	}
	return len(c.Routines) > 0 && len(c.Triggers) > 0
}

func catalogFingerprint(fields ...any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(fields) != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})))
}

var dimensionCast = regexp.MustCompile(`::bit\(([1-9][0-9]{0,4})\)`)
var dimensionCall = regexp.MustCompile(`openclaw_vector\(NEW\."embedding", ([1-9][0-9]{0,4})\)`)

func normalizeDimensions(value string, pattern *regexp.Regexp) string {
	return pattern.ReplaceAllStringFunc(value, func(match string) string {
		n := pattern.FindStringSubmatch(match)[1]
		if dim, _ := strconv.Atoi(n); dim <= 16000 {
			return strings.Replace(match, n, "$dimensions", 1)
		}
		return match
	})
}

func normalizeSchema(value, schema string) string {
	value = strings.ReplaceAll(value, pgx.Identifier{schema}.Sanitize()+".", "$schema.")
	return strings.ReplaceAll(value, schema+".", "$schema.")
}

type visitDefinition func(key, fingerprint string) error

func trusted(known map[string][]string, refusal string) visitDefinition {
	return func(key, fingerprint string) error {
		if !slices.Contains(known[key], fingerprint) {
			return errors.New(refusal)
		}
		return nil
	}
}

func readExpressions(ctx context.Context, tx pgx.Tx, schema string, visit visitDefinition, query string, args ...any) error {
	rows, err := tx.Query(ctx, query, append([]any{schema}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, table, name, def string
		if err := rows.Scan(&kind, &table, &name, &def); err != nil {
			return err
		}
		if kind != "view" {
			def = normalizeSchema(def, schema)
		}
		key := kind + ":" + table + ":" + name
		if key == "default:memory_index_chunks_vec:embedding_bits" {
			def = normalizeDimensions(def, dimensionCast)
		}
		if err := visit(key, catalogFingerprint(kind, table, name, def)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func readRoutines(ctx context.Context, tx pgx.Tx, schema string, visit visitDefinition) error {
	rows, err := tx.Query(ctx, routinesSQL, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, args, result, lang, volatility, parallel, source string
		var strict, security, leak bool
		var config []string
		if err := rows.Scan(&name, &args, &result, &lang, &volatility, &strict, &security, &parallel, &leak, &config, &source); err != nil {
			return err
		}
		for i, setting := range config {
			if schema != "pg_temp" && schema != "$user" && (setting == "search_path="+schema || setting == "search_path="+pgx.Identifier{schema}.Sanitize()) {
				config[i] = "search_path=$schema"
			}
		}
		if name == "memory_index_chunks_vec_sync" {
			source = normalizeDimensions(source, dimensionCall)
		}
		if err := visit(name, catalogFingerprint(name, args, result, lang, volatility, strict, security, parallel, leak, config, source)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func readTriggers(ctx context.Context, tx pgx.Tx, schema string, visit visitDefinition) error {
	rows, err := tx.Query(ctx, triggersSQL, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name, table, def string
		if err := rows.Scan(&name, &table, &def); err != nil {
			return err
		}
		if err := visit(name, catalogFingerprint(name, table, normalizeSchema(def, schema))); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (c TrustedCatalog) verifyViews(ctx context.Context, tx pgx.Tx, schema string, views []uint32) error {
	var count int
	known := trusted(c.Expressions, "unknown native schema expression")
	err := readExpressions(ctx, tx, schema, func(key, fingerprint string) error {
		count++
		return known(key, fingerprint)
	}, viewsSQL, views)
	if err == nil && len(views) != count {
		return errors.New("unsupported native view")
	}
	return err
}

func (c TrustedCatalog) verifyCatalog(ctx context.Context, tx pgx.Tx, schema string, views []uint32) error {
	if views == nil {
		views = []uint32{}
	}
	var reason string
	err := tx.QueryRow(ctx, unsafeObjectsSQL, schema, views).Scan(&reason)
	if err == nil {
		return fmt.Errorf("unsafe agent schema: %s", reason)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := readExpressions(ctx, tx, schema, trusted(c.Expressions, "unknown native schema expression"), expressionsSQL); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, unsafeTypesSQL, schema).Scan(&reason)
	if err == nil {
		return errors.New("unknown native column type")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := readRoutines(ctx, tx, schema, trusted(c.Routines, "unknown native routine")); err != nil {
		return err
	}
	return readTriggers(ctx, tx, schema, trusted(c.Triggers, "unknown native trigger"))
}
