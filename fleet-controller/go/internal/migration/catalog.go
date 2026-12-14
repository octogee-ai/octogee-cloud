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
	Family                          string `json:"family,omitempty"`
	SourceSHA                       string `json:"sourceSha"`
	Routines, Triggers, Expressions map[string][]string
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
	if json.Unmarshal(raw, &out) != nil || !commitSHA.MatchString(out.SourceSHA) || out.Family != family || len(out.Expressions) == 0 ||
		family == "" && (len(out.Routines) == 0 || len(out.Triggers) == 0) ||
		family == "state" && (pin != out.SourceSHA || out.Routines == nil || out.Triggers == nil || len(out.Routines) > 0 || len(out.Triggers) > 0) {
		return TrustedCatalog{}, errors.New("missing native schema catalog")
	}
	return out, nil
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
func (c TrustedCatalog) verifyExpressions(ctx context.Context, tx pgx.Tx, query, schema string, views []uint32) error {
	args := []any{schema}
	if views != nil {
		args = append(args, views)
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var count int
	for rows.Next() {
		count++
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
		if !slices.Contains(c.Expressions[key], catalogFingerprint(kind, table, name, def)) {
			return errors.New("unknown native schema expression")
		}
	}
	if views != nil && len(views) != count {
		return errors.New("unsupported native view")
	}
	return rows.Err()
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
	if err := c.verifyExpressions(ctx, tx, expressionsSQL, schema, nil); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, unsafeTypesSQL, schema).Scan(&reason)
	if err == nil {
		return errors.New("unknown native column type")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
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
		if !slices.Contains(c.Routines[name], catalogFingerprint(name, args, result, lang, volatility, strict, security, parallel, leak, config, source)) {
			return errors.New("unknown native routine")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	triggers, err := tx.Query(ctx, triggersSQL, schema)
	if err != nil {
		return err
	}
	defer triggers.Close()
	for triggers.Next() {
		var name, table, def string
		if err := triggers.Scan(&name, &table, &def); err != nil {
			return err
		}
		if !slices.Contains(c.Triggers[name], catalogFingerprint(name, table, normalizeSchema(def, schema))) {
			return errors.New("unknown native trigger")
		}
	}
	return triggers.Err()
}
