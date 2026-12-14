package platformstate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type ServerNow struct{}

var ServerNowMarker = ServerNow{}

type ClearField struct{}

var Clear = ClearField{}

type ColumnType string

const (
	ColText    ColumnType = "text"
	ColBigint  ColumnType = "bigint"
	ColInteger ColumnType = "integer"
	ColBoolean ColumnType = "boolean"
	ColDouble  ColumnType = "double precision"
	ColJSONB   ColumnType = "jsonb"
)

type ColumnSpec struct {
	Field      string
	Column     string
	Type       ColumnType
	NullAsNull bool
}

type TableSpec struct {
	Table           string
	Aggregate       string
	KeyColumns      []string
	Columns         []ColumnSpec
	Constants       map[string]any
	ImmutableFields []string
}

func snakeCase(field string) string {
	var b strings.Builder
	for i := 0; i < len(field); i++ {
		c := field[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('_')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func col(field string, typ ColumnType, opts ...func(*ColumnSpec)) ColumnSpec {
	spec := ColumnSpec{
		Field:  field,
		Column: snakeCase(field),
		Type:   typ,
	}
	for _, opt := range opts {
		opt(&spec)
	}
	return spec
}

func withColumn(name string) func(*ColumnSpec) {
	return func(s *ColumnSpec) { s.Column = name }
}

func withNullAsNull() func(*ColumnSpec) {
	return func(s *ColumnSpec) { s.NullAsNull = true }
}

type SQLParams struct {
	Values []any
}

func (p *SQLParams) Add(val any, cast string) string {
	p.Values = append(p.Values, val)
	idx := "$" + strconv.Itoa(len(p.Values))
	if cast != "" {
		return idx + "::" + cast
	}
	return idx
}

func isClearValue(v any) bool {
	if _, ok := v.(ClearField); ok {
		return true
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	flag, exists := m["clear"]
	b, isBool := flag.(bool)
	return exists && isBool && b
}

func isServerNowValue(v any) bool {
	if _, ok := v.(ServerNow); ok {
		return true
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	flag, exists := m["serverNow"]
	b, isBool := flag.(bool)
	return exists && isBool && b
}

func containsServerNow(v any) bool {
	if isServerNowValue(v) {
		return true
	}
	switch typed := v.(type) {
	case []any:
		for _, item := range typed {
			if containsServerNow(item) {
				return true
			}
		}
	case map[string]any:
		for _, item := range typed {
			if containsServerNow(item) {
				return true
			}
		}
	}
	return false
}

func resolveJSONValue(v any, now *int64, removeNestedClears bool, path string) (any, error) {
	if isServerNowValue(v) {
		if now == nil {
			return nil, fmt.Errorf("%s holds a server time but none was resolved", path)
		}
		return *now, nil
	}
	if isClearValue(v) {
		return nil, fmt.Errorf("clear marker is only valid at a patch field position; found at %s", path)
	}
	switch typed := v.(type) {
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			res, err := resolveJSONValue(item, now, false, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = res
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, item := range typed {
			if isClearValue(item) && removeNestedClears {
				continue
			}
			res, err := resolveJSONValue(item, now, removeNestedClears, path+"."+k)
			if err != nil {
				return nil, err
			}
			out[k] = res
		}
		return out, nil
	default:
		return v, nil
	}
}

func resolveMergeValue(v any, now *int64, path string) (any, error) {
	if isServerNowValue(v) {
		return resolveJSONValue(v, now, false, path)
	}
	if _, ok := v.([]any); ok {
		return resolveJSONValue(v, now, false, path)
	}
	if isClearValue(v) {
		return map[string]any{"clear": true}, nil
	}
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for k, item := range m {
			res, err := resolveMergeValue(item, now, path+"."+k)
			if err != nil {
				return nil, err
			}
			out[k] = res
		}
		return out, nil
	}
	return v, nil
}

func encodeColumn(spec ColumnSpec, val any, params *SQLParams, now *int64) (string, error) {
	if val == nil {
		if spec.Type == ColJSONB {
			return params.Add("null", "jsonb"), nil
		}
		return "NULL", nil
	}
	if spec.Type == ColJSONB {
		resolved, err := resolveJSONValue(val, now, false, spec.Field)
		if err != nil {
			return "", err
		}
		raw, err := json.Marshal(resolved)
		if err != nil {
			return "", err
		}
		return params.Add(string(raw), "jsonb"), nil
	}
	if isServerNowValue(val) {
		if spec.Type != ColBigint {
			return "", fmt.Errorf("%s is not a time column and cannot take a server time", spec.Field)
		}
		if now == nil {
			return "$schema.now_ms()", nil
		}
		return params.Add(*now, "bigint"), nil
	}
	if isClearValue(val) {
		return "", fmt.Errorf("clear marker is only valid at a patch field position; found at %s", spec.Field)
	}
	return params.Add(val, string(spec.Type)), nil
}

func scanRows(rows pgx.Rows) ([]map[string]any, error) {
	defer rows.Close()
	fds := rows.FieldDescriptions()
	var out []map[string]any
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := make(map[string]any, len(fds))
		for i, fd := range fds {
			v := vals[i]
			if raw, ok := v.([]byte); ok && (fd.DataTypeOID == 114 || fd.DataTypeOID == 3802) {
				var parsed any
				if err := json.Unmarshal(raw, &parsed); err == nil {
					v = parsed
				}
			}
			row[string(fd.Name)] = v
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func rowInt64(row map[string]any, colName string) (int64, bool) {
	v, ok := row[colName]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int16:
		return int64(n), true
	case int32:
		return int64(n), true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

func rowInt(row map[string]any, colName string) (int, bool) {
	n, ok := rowInt64(row, colName)
	return int(n), ok
}

func rowString(row map[string]any, colName string) (string, bool) {
	v, ok := row[colName]
	if !ok || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func rowBool(row map[string]any, colName string) (bool, bool) {
	v, ok := row[colName]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func rowStringSlice(row map[string]any, colName string) []string {
	v, ok := row[colName]
	if !ok || v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []string:
		return arr
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func revisionOfRow(row map[string]any) string {
	if n, ok := rowInt64(row, "revision"); ok {
		return strconv.FormatInt(n, 10)
	}
	if s, ok := rowString(row, "revision"); ok {
		return s
	}
	return ""
}

type FenceMatch string

const (
	FenceEquals       FenceMatch = "equals"
	FenceOneOf        FenceMatch = "oneOf"
	FenceNullOrEquals FenceMatch = "nullOrEquals"
	FenceRevision     FenceMatch = "revision"
)

type FenceCheck struct {
	Fence    string
	Column   *ColumnSpec
	Match    FenceMatch
	Expected any
}

func RevisionFence(expected string) []FenceCheck {
	if expected == "" {
		return nil
	}
	return []FenceCheck{{Fence: "revision", Match: FenceRevision, Expected: expected}}
}

func EqualsFence(fence string, spec ColumnSpec, expected any) []FenceCheck {
	s := spec
	return []FenceCheck{{Fence: fence, Column: &s, Match: FenceEquals, Expected: expected}}
}

func NullOrEqualsFence(fence string, spec ColumnSpec, expected any) []FenceCheck {
	if expected == nil {
		return nil
	}
	s := spec
	return []FenceCheck{{Fence: fence, Column: &s, Match: FenceNullOrEquals, Expected: expected}}
}

func OneOfFence(fence string, spec ColumnSpec, expected []any) []FenceCheck {
	if len(expected) == 0 {
		return nil
	}
	s := spec
	return []FenceCheck{{Fence: fence, Column: &s, Match: FenceOneOf, Expected: expected}}
}

type RecordTarget struct {
	Table TableSpec
	Key   []any
}

func recordKeyOf(target RecordTarget) RecordKey {
	parts := make([]string, len(target.Key))
	for i, k := range target.Key {
		parts[i] = fmt.Sprint(k)
	}
	return RecordKey{
		Aggregate: target.Table.Aggregate,
		Key:       strings.Join(parts, "/"),
	}
}

func findColumnByColumnName(table TableSpec, colName string) (ColumnSpec, bool) {
	for _, c := range table.Columns {
		if c.Column == colName {
			return c, true
		}
	}
	return ColumnSpec{}, false
}

func findColumnByFieldName(table TableSpec, field string) (ColumnSpec, bool) {
	for _, c := range table.Columns {
		if c.Field == field {
			return c, true
		}
	}
	return ColumnSpec{}, false
}

func keyPredicate(target RecordTarget, params *SQLParams) (string, error) {
	if len(target.Key) != len(target.Table.KeyColumns) {
		return "", fmt.Errorf("%s is keyed by %s; got %d key values", target.Table.Table, strings.Join(target.Table.KeyColumns, ", "), len(target.Key))
	}
	parts := make([]string, len(target.Table.KeyColumns))
	for i, colName := range target.Table.KeyColumns {
		cast := "text"
		if spec, ok := findColumnByColumnName(target.Table, colName); ok {
			cast = string(spec.Type)
		}
		parts[i] = fmt.Sprintf("%s = %s", colName, params.Add(target.Key[i], cast))
	}
	return strings.Join(parts, " AND "), nil
}

func nilFenceValue(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Map, reflect.Slice, reflect.Ptr:
		return v.IsNil()
	default:
		return false
	}
}

func fencePredicate(check FenceCheck, params *SQLParams) (string, error) {
	if check.Match == FenceRevision || check.Column == nil {
		return fmt.Sprintf("revision::text = %s", params.Add(check.Expected, "text")), nil
	}
	name := check.Column.Column
	cast := string(check.Column.Type)
	switch check.Match {
	case FenceOneOf:
		allowed, _ := check.Expected.([]any)
		if check.Column.Type == ColJSONB {
			encoded := make([]string, len(allowed))
			for i, item := range allowed {
				b, err := json.Marshal(item)
				if err != nil {
					return "", err
				}
				encoded[i] = string(b)
			}
			return fmt.Sprintf("%s = ANY(%s)", name, params.Add(encoded, "jsonb[]")), nil
		}
		return fmt.Sprintf("%s = ANY(%s)", name, params.Add(allowed, cast+"[]")), nil
	case FenceNullOrEquals:
		val := check.Expected
		if check.Column.Type == ColJSONB {
			b, err := json.Marshal(val)
			if err != nil {
				return "", err
			}
			val = string(b)
		}
		return fmt.Sprintf("(%s IS NULL OR %s = %s)", name, name, params.Add(val, cast)), nil
	default:
		if nilFenceValue(check.Expected) {
			if check.Column.Type == ColJSONB {
				return fmt.Sprintf("(%s IS NULL OR %s = 'null'::jsonb)", name, name), nil
			}
			return name + " IS NULL", nil
		}
		val := check.Expected
		if check.Column.Type == ColJSONB {
			b, err := json.Marshal(val)
			if err != nil {
				return "", err
			}
			val = string(b)
		}
		return fmt.Sprintf("%s = %s", name, params.Add(val, cast)), nil
	}
}

func fenceHolds(check FenceCheck, actual any) bool {
	if check.Match == FenceRevision || check.Column == nil {
		return fmt.Sprint(actual) == fmt.Sprint(check.Expected)
	}
	switch check.Match {
	case FenceOneOf:
		allowed, _ := check.Expected.([]any)
		for _, item := range allowed {
			if deepEqualJSON(item, actual) {
				return true
			}
		}
		return false
	case FenceNullOrEquals:
		if actual == nil {
			return true
		}
		return deepEqualJSON(check.Expected, actual)
	default:
		return deepEqualJSON(check.Expected, actual)
	}
}

func deepEqualJSON(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	var av, bv any
	if err := json.Unmarshal(ab, &av); err != nil {
		return reflect.DeepEqual(a, b)
	}
	if err := json.Unmarshal(bb, &bv); err != nil {
		return reflect.DeepEqual(a, b)
	}
	return reflect.DeepEqual(av, bv)
}

func failFencedMutation(ctx context.Context, session Session, operation string, target RecordTarget, fences []FenceCheck) error {
	record := recordKeyOf(target)
	params := &SQLParams{}
	colSet := map[string]bool{"revision": true}
	cols := []string{"revision"}
	for _, c := range fences {
		if c.Column != nil && !colSet[c.Column.Column] {
			colSet[c.Column.Column] = true
			cols = append(cols, c.Column.Column)
		}
	}
	pred, err := keyPredicate(target, params)
	if err != nil {
		return err
	}
	rowsRaw, err := session.QueryRaw(ctx, fmt.Sprintf("SELECT %s FROM $schema.%s WHERE %s", strings.Join(cols, ", "), target.Table.Table, pred), params.Values...)
	if err != nil {
		return err
	}
	rows, err := scanRows(rowsRaw)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return &MissingRecordError{Record: record}
	}
	row := rows[0]
	for _, check := range fences {
		var actual any
		if check.Match == FenceRevision || check.Column == nil {
			actual = revisionOfRow(row)
		} else {
			actual = row[check.Column.Column]
		}
		if !fenceHolds(check, actual) {
			return &FenceMismatchError{
				Record:   record,
				Fence:    check.Fence,
				Expected: check.Expected,
				Actual:   actual,
			}
		}
	}
	return fmt.Errorf("%s found %s %s unchanged although every fence holds", operation, record.Aggregate, record.Key)
}

func ServerNowMillis(ctx context.Context, session Session) (int64, error) {
	rowsRaw, err := session.QueryRaw(ctx, "SELECT $schema.now_ms() AS now")
	if err != nil {
		return 0, err
	}
	rows, err := scanRows(rowsRaw)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, fmt.Errorf("now_ms returned no rows")
	}
	n, ok := rowInt64(rows[0], "now")
	if !ok {
		return 0, fmt.Errorf("now_ms returned invalid value %v", rows[0]["now"])
	}
	return n, nil
}

func SelectRecords(ctx context.Context, session Session, operation, sqlText string, args ...any) ([]map[string]any, error) {
	rows, err := session.Query(ctx, operation, sqlText, args...)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

func SelectByKey(ctx context.Context, session Session, operation string, target RecordTarget) (map[string]any, error) {
	params := &SQLParams{}
	pred, err := keyPredicate(target, params)
	if err != nil {
		return nil, err
	}
	rows, err := SelectRecords(ctx, session, operation, fmt.Sprintf("SELECT * FROM $schema.%s WHERE %s", target.Table.Table, pred), params.Values...)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

func inputFieldEntries(table TableSpec, record RecordKey, input map[string]any) ([]struct {
	spec  ColumnSpec
	value any
}, error) {
	for field, expected := range table.Constants {
		if actual, ok := input[field]; ok && actual != expected {
			return nil, &MalformedRecordError{
				Record: record,
				Detail: fmt.Sprintf("field %s must be %v, got %v", field, expected, actual),
			}
		}
	}
	var out []struct {
		spec  ColumnSpec
		value any
	}
	for field, value := range input {
		if field == "revision" {
			continue
		}
		if _, isConst := table.Constants[field]; isConst {
			continue
		}
		spec, ok := findColumnByFieldName(table, field)
		if !ok {
			return nil, &MalformedRecordError{
				Record: record,
				Detail: fmt.Sprintf("field %s has no column in %s", field, table.Table),
			}
		}
		out = append(out, struct {
			spec  ColumnSpec
			value any
		}{spec: spec, value: value})
	}
	return out, nil
}

func keyValuesFromMap(table TableSpec, input map[string]any) ([]any, error) {
	out := make([]any, len(table.KeyColumns))
	for i, colName := range table.KeyColumns {
		spec, ok := findColumnByColumnName(table, colName)
		if !ok {
			return nil, fmt.Errorf("%s key column %s has no column spec", table.Table, colName)
		}
		v, exists := input[spec.Field]
		if !exists || v == nil {
			return nil, fmt.Errorf("%s record is missing its key %s", table.Table, colName)
		}
		out[i] = v
	}
	return out, nil
}

func InsertRecord(ctx context.Context, session Session, operation string, table TableSpec, input map[string]any, putMode bool) error {
	keys, err := keyValuesFromMap(table, input)
	if err != nil {
		return err
	}
	record := recordKeyOf(RecordTarget{Table: table, Key: keys})
	entries, err := inputFieldEntries(table, record, input)
	if err != nil {
		return err
	}
	var now *int64
	for _, e := range entries {
		if e.spec.Type == ColJSONB && containsServerNow(e.value) {
			n, err := ServerNowMillis(ctx, session)
			if err != nil {
				return err
			}
			now = &n
			break
		}
	}

	params := &SQLParams{}
	cols := make([]string, 0, len(table.Columns))
	vals := make([]string, 0, len(table.Columns))
	presentCols := map[string]bool{}
	for _, e := range entries {
		encoded, err := encodeColumn(e.spec, e.value, params, now)
		if err != nil {
			return err
		}
		cols = append(cols, e.spec.Column)
		vals = append(vals, encoded)
		presentCols[e.spec.Column] = true
	}

	conflict := ""
	if putMode {
		for _, spec := range table.Columns {
			if presentCols[spec.Column] {
				continue
			}
			cols = append(cols, spec.Column)
			vals = append(vals, "DEFAULT")
		}
		keySet := map[string]bool{}
		for _, k := range table.KeyColumns {
			keySet[k] = true
		}
		var updates []string
		for _, c := range cols {
			if !keySet[c] {
				updates = append(updates, fmt.Sprintf("%s = EXCLUDED.%s", c, c))
			}
		}
		if len(updates) == 0 {
			conflict = fmt.Sprintf(" ON CONFLICT (%s) DO NOTHING", strings.Join(table.KeyColumns, ", "))
		} else {
			conflict = fmt.Sprintf(" ON CONFLICT (%s) DO UPDATE SET %s", strings.Join(table.KeyColumns, ", "), strings.Join(updates, ", "))
		}
	}

	sqlText := fmt.Sprintf("INSERT INTO $schema.%s (%s) VALUES (%s)%s", table.Table, strings.Join(cols, ", "), strings.Join(vals, ", "), conflict)
	_, err = session.Exec(ctx, operation, record, sqlText, params.Values...)
	return err
}

func UpdateRecord(ctx context.Context, session Session, operation string, target RecordTarget, patch map[string]any, fences []FenceCheck) error {
	record := recordKeyOf(target)
	entries, err := inputFieldEntries(target.Table, record, patch)
	if err != nil {
		return err
	}
	immutable := map[string]bool{}
	for _, f := range target.Table.ImmutableFields {
		immutable[f] = true
	}
	keyCols := map[string]bool{}
	for _, k := range target.Table.KeyColumns {
		keyCols[k] = true
	}
	for _, e := range entries {
		if immutable[e.spec.Field] || keyCols[e.spec.Column] {
			return fmt.Errorf("%s cannot change %s", operation, e.spec.Field)
		}
	}

	var now *int64
	for _, e := range entries {
		if !isClearValue(e.value) && e.spec.Type == ColJSONB && containsServerNow(e.value) {
			n, err := ServerNowMillis(ctx, session)
			if err != nil {
				return err
			}
			now = &n
			break
		}
	}

	params := &SQLParams{}
	assignments := make([]string, 0, len(entries)+1)
	for _, e := range entries {
		if isClearValue(e.value) {
			assignments = append(assignments, e.spec.Column+" = NULL")
		} else {
			encoded, err := encodeColumn(e.spec, e.value, params, now)
			if err != nil {
				return err
			}
			assignments = append(assignments, e.spec.Column+" = "+encoded)
		}
	}
	if len(assignments) == 0 {
		assignments = append(assignments, target.Table.KeyColumns[0]+" = "+target.Table.KeyColumns[0])
	}
	return applyAssignments(ctx, session, operation, target, assignments, params, fences)
}

func MergeJSONColumn(ctx context.Context, session Session, operation string, target RecordTarget, spec ColumnSpec, additions map[string]any, fences []FenceCheck) error {
	var now *int64
	if containsServerNow(additions) {
		n, err := ServerNowMillis(ctx, session)
		if err != nil {
			return err
		}
		now = &n
	}
	params := &SQLParams{}
	encoded, err := encodeColumn(spec, additions, params, now)
	if err != nil {
		return err
	}
	assignment := fmt.Sprintf("%s = %s || %s", spec.Column, spec.Column, encoded)
	return applyAssignments(ctx, session, operation, target, []string{assignment}, params, fences)
}

func applyAssignments(ctx context.Context, session Session, operation string, target RecordTarget, assignments []string, params *SQLParams, fences []FenceCheck) error {
	record := recordKeyOf(target)
	pred, err := keyPredicate(target, params)
	if err != nil {
		return err
	}
	conditions := []string{pred}
	for _, f := range fences {
		fp, err := fencePredicate(f, params)
		if err != nil {
			return err
		}
		conditions = append(conditions, fp)
	}
	sqlText := fmt.Sprintf("UPDATE $schema.%s SET %s WHERE %s RETURNING revision", target.Table.Table, strings.Join(assignments, ", "), strings.Join(conditions, " AND "))

	if len(fences) == 0 {
		tag, err := session.Exec(ctx, operation, record, sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return &MissingRecordError{Record: record}
		}
		return nil
	}

	return session.Atomically(ctx, operation, func(fenced Session) error {
		tag, err := fenced.Exec(ctx, operation, record, sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return failFencedMutation(ctx, fenced, operation, target, fences)
		}
		return nil
	})
}

func DeleteRecord(ctx context.Context, session Session, operation string, target RecordTarget, fences []FenceCheck) error {
	record := recordKeyOf(target)
	params := &SQLParams{}
	pred, err := keyPredicate(target, params)
	if err != nil {
		return err
	}
	conditions := []string{pred}
	for _, f := range fences {
		fp, err := fencePredicate(f, params)
		if err != nil {
			return err
		}
		conditions = append(conditions, fp)
	}
	sqlText := fmt.Sprintf("DELETE FROM $schema.%s WHERE %s RETURNING 1 AS deleted", target.Table.Table, strings.Join(conditions, " AND "))

	if len(fences) == 0 {
		_, err := session.Exec(ctx, operation, record, sqlText, params.Values...)
		return err
	}

	return session.Atomically(ctx, operation, func(fenced Session) error {
		tag, err := fenced.Exec(ctx, operation, record, sqlText, params.Values...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return failFencedMutation(ctx, fenced, operation, target, fences)
		}
		return nil
	})
}

func UpsertRecord(ctx context.Context, session Session, operation string, table TableSpec, initial, patch map[string]any) (int64, error) {
	insertMap := make(map[string]any, len(initial)+len(patch))
	maps.Copy(insertMap, initial)
	for k, v := range patch {
		if isClearValue(v) {
			delete(insertMap, k)
		} else {
			insertMap[k] = v
		}
	}
	keys, err := keyValuesFromMap(table, insertMap)
	if err != nil {
		return 0, &MalformedRecordError{Record: RecordKey{Aggregate: table.Aggregate, Key: ""}, Detail: err.Error()}
	}
	record := recordKeyOf(RecordTarget{Table: table, Key: keys})
	inserted, err := inputFieldEntries(table, record, insertMap)
	if err != nil {
		return 0, err
	}
	updated, err := inputFieldEntries(table, record, patch)
	if err != nil {
		return 0, err
	}
	immutable := map[string]bool{}
	for _, f := range table.ImmutableFields {
		immutable[f] = true
	}
	keyCols := map[string]bool{}
	for _, k := range table.KeyColumns {
		keyCols[k] = true
	}
	for _, e := range updated {
		if immutable[e.spec.Field] || keyCols[e.spec.Column] {
			return 0, fmt.Errorf("%s cannot change %s", operation, e.spec.Field)
		}
	}

	var now *int64
	for _, e := range inserted {
		if e.spec.Type == ColJSONB && containsServerNow(e.value) {
			n, err := ServerNowMillis(ctx, session)
			if err != nil {
				return 0, err
			}
			now = &n
			break
		}
	}
	if now == nil {
		for _, e := range updated {
			if !isClearValue(e.value) && e.spec.Type == ColJSONB && containsServerNow(e.value) {
				n, err := ServerNowMillis(ctx, session)
				if err != nil {
					return 0, err
				}
				now = &n
				break
			}
		}
	}

	params := &SQLParams{}
	cols := make([]string, 0, len(inserted))
	vals := make([]string, 0, len(inserted))
	for _, e := range inserted {
		enc, err := encodeColumn(e.spec, e.value, params, now)
		if err != nil {
			return 0, err
		}
		cols = append(cols, e.spec.Column)
		vals = append(vals, enc)
	}
	assignments := make([]string, 0, len(updated))
	for _, e := range updated {
		if isClearValue(e.value) {
			assignments = append(assignments, e.spec.Column+" = NULL")
		} else {
			enc, err := encodeColumn(e.spec, e.value, params, now)
			if err != nil {
				return 0, err
			}
			assignments = append(assignments, e.spec.Column+" = "+enc)
		}
	}
	conflict := "DO NOTHING"
	if len(assignments) > 0 {
		conflict = "DO UPDATE SET " + strings.Join(assignments, ", ")
	}
	sqlText := fmt.Sprintf(
		"INSERT INTO $schema.%s (%s) VALUES (%s) ON CONFLICT (%s) %s RETURNING revision",
		table.Table, strings.Join(cols, ", "), strings.Join(vals, ", "), strings.Join(table.KeyColumns, ", "), conflict,
	)
	tag, err := session.Exec(ctx, operation, record, sqlText, params.Values...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
