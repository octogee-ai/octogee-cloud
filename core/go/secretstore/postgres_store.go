package secretstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	DefaultSchema     = "platform"
	MaxSecretVersions = 5
)

var secretNameRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)

type SecretNotFoundError struct {
	Message string
}

func (e *SecretNotFoundError) Error() string {
	return e.Message
}

func IsSecretNotFound(err error) bool {
	var notFound *SecretNotFoundError
	return errors.As(err, &notFound)
}

type SecretWrite struct {
	Name   string
	Value  string
	Labels map[string]string
}

type SecretVersionWriteResult struct {
	OK          bool
	Reason      string
	VersionName string
}

type SubscriptionSecretVersionResult struct {
	OK          bool
	Changed     bool
	VersionName string
	Destroyed   int
	Reason      string
}

type SecretStore interface {
	WriteSecret(ctx context.Context, input SecretWrite) (string, error)
	AddSecretVersionIfExists(ctx context.Context, name, value string) (SecretVersionWriteResult, error)
	AddSecretVersionKeepingLatest(ctx context.Context, name, value string) (SubscriptionSecretVersionResult, error)
	SecretExists(ctx context.Context, name string) (bool, error)
	ReadSecret(ctx context.Context, name, version string) (string, error)
	ReadSecretWithLabels(ctx context.Context, name, version string) (string, map[string]string, error)
	ArchiveSecret(ctx context.Context, name string) (int, error)
	DeleteSecret(ctx context.Context, name string) (bool, error)
	ProvisionGatewayAuthSecret(ctx context.Context, gatewayID, gatewayServiceAccount string) (string, bool, error)
}

type sealedEnvelope struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
	Value   string `json:"value"`
}

type versionRow struct {
	name       string
	version    int
	keyID      string
	ciphertext string
	enabled    bool
}

type PostgresSecretStore struct {
	pool      *pgxpool.Pool
	keys      *KeyRing
	table     string
	versions  string
	activeKey string
}

func NewPostgresSecretStore(pool *pgxpool.Pool, keys *KeyRing, schema ...string) *PostgresSecretStore {
	s := DefaultSchema
	if len(schema) > 0 && schema[0] != "" {
		s = schema[0]
	}
	ident := pgx.Identifier{s}.Sanitize()
	return &PostgresSecretStore{
		pool:      pool,
		keys:      keys,
		table:     ident + ".runtime_secrets",
		versions:  ident + ".runtime_secret_versions",
		activeKey: ident + ".runtime_secret_key",
	}
}

func validateSecretName(name string) (string, error) {
	if !secretNameRegex.MatchString(name) {
		return "", errors.New("invalid secret name")
	}
	return name, nil
}

func parseSecretVersion(version string) (*int, error) {
	if version == "" || version == "latest" {
		return nil, nil
	}
	if len(version) > 10 || version[0] < '1' || version[0] > '9' {
		return nil, errors.New("invalid secret version")
	}
	for i := 1; i < len(version); i++ {
		if version[i] < '0' || version[i] > '9' {
			return nil, errors.New("invalid secret version")
		}
	}
	n, err := strconv.Atoi(version)
	if err != nil || n < 1 || n > 2147483647 {
		return nil, errors.New("invalid secret version")
	}
	return &n, nil
}

func runtimeSecretEncryptionContext(name string, version int) (string, error) {
	return SecretEncryptionContext("runtime_secrets", name, strconv.Itoa(version))
}

func sealSecretValue(ctx context.Context, enc Encryptor, name string, version int, value string) (string, error) {
	raw, err := json.Marshal(sealedEnvelope{
		Name:    name,
		Version: version,
		Value:   value,
	})
	if err != nil {
		return "", err
	}
	secCtx, err := runtimeSecretEncryptionContext(name, version)
	if err != nil {
		return "", err
	}
	return enc.Encrypt(ctx, string(raw), secCtx)
}

func openSecretRow(ctx context.Context, keys *KeyRing, row versionRow) (string, error) {
	enc, err := keys.Encryptor(row.keyID)
	if err != nil {
		return "", err
	}
	secCtx, err := runtimeSecretEncryptionContext(row.name, row.version)
	if err != nil {
		return "", err
	}
	plaintext, err := enc.Decrypt(ctx, row.ciphertext, secCtx)
	if err != nil {
		if !strings.HasPrefix(row.ciphertext, contextualEnvelope) &&
			!strings.HasPrefix(row.ciphertext, kmsAADEnvelope) &&
			!strings.HasPrefix(row.ciphertext, kmsDEKEnvelopeV2) {
			plaintext, err = enc.Decrypt(ctx, row.ciphertext, "")
		}
		if err != nil {
			return "", err
		}
	}
	var parsed struct {
		Name    *string `json:"name"`
		Version *int    `json:"version"`
		Value   *string `json:"value"`
	}
	if err := json.Unmarshal([]byte(plaintext), &parsed); err != nil {
		return "", err
	}
	if parsed.Name == nil || *parsed.Name != row.name ||
		parsed.Version == nil || *parsed.Version != row.version ||
		parsed.Value == nil {
		return "", errors.New("secret ciphertext does not match its row")
	}
	return *parsed.Value, nil
}

func (s *PostgresSecretStore) withTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *PostgresSecretStore) ensureSecret(ctx context.Context, tx pgx.Tx, name string) (bool, error) {
	var tagRows int64
	if tx != nil {
		tag, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (name) VALUES ($1) ON CONFLICT DO NOTHING", s.table), name)
		if err != nil {
			return false, err
		}
		tagRows = tag.RowsAffected()
	} else {
		tag, err := s.pool.Exec(ctx, fmt.Sprintf("INSERT INTO %s (name) VALUES ($1) ON CONFLICT DO NOTHING", s.table), name)
		if err != nil {
			return false, err
		}
		tagRows = tag.RowsAffected()
	}
	return tagRows == 1, nil
}

func (s *PostgresSecretStore) lockKey(ctx context.Context, tx pgx.Tx, lockMode string) (string, error) {
	if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (key_id) VALUES ($1) ON CONFLICT DO NOTHING", s.activeKey), s.keys.TargetKeyID()); err != nil {
		return "", err
	}
	var keyID string
	err := tx.QueryRow(ctx, fmt.Sprintf("SELECT key_id FROM %s WHERE singleton FOR %s", s.activeKey, lockMode)).Scan(&keyID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errors.New("secret store active key is missing")
		}
		return "", err
	}
	return keyID, nil
}

func (s *PostgresSecretStore) lockSecret(ctx context.Context, tx pgx.Tx, name string) (int, bool, error) {
	var lastVersion int
	err := tx.QueryRow(ctx, fmt.Sprintf("SELECT last_version FROM %s WHERE name = $1 FOR UPDATE", s.table), name).Scan(&lastVersion)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	return lastVersion, true, nil
}

func (s *PostgresSecretStore) latestEnabled(ctx context.Context, tx pgx.Tx, name string, version int) (*versionRow, error) {
	var row versionRow
	err := tx.QueryRow(
		ctx,
		fmt.Sprintf("SELECT name, version, key_id, ciphertext, enabled FROM %s WHERE name = $1 AND version = $2 AND enabled", s.versions),
		name, version,
	).Scan(&row.name, &row.version, &row.keyID, &row.ciphertext, &row.enabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (s *PostgresSecretStore) appendVersion(ctx context.Context, tx pgx.Tx, input SecretWrite, keyID string) (int, string, error) {
	var labelsJSON []byte
	if input.Labels != nil {
		var err error
		labelsJSON, err = json.Marshal(input.Labels)
		if err != nil {
			return 0, "", err
		}
	}
	var version int
	err := tx.QueryRow(
		ctx,
		fmt.Sprintf("UPDATE %s SET last_version = last_version + 1, labels = COALESCE($2::jsonb, labels) WHERE name = $1 RETURNING last_version", s.table),
		input.Name, labelsJSON,
	).Scan(&version)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, "", &SecretNotFoundError{Message: fmt.Sprintf("secret %s does not exist", input.Name)}
		}
		return 0, "", err
	}
	enc, err := s.keys.Encryptor(keyID)
	if err != nil {
		return 0, "", err
	}
	ct, err := sealSecretValue(ctx, enc, input.Name, version, input.Value)
	if err != nil {
		return 0, "", err
	}
	if _, err := tx.Exec(
		ctx,
		fmt.Sprintf("INSERT INTO %s (name, version, key_id, ciphertext) VALUES ($1, $2, $3, $4)", s.versions),
		input.Name, version, keyID, ct,
	); err != nil {
		return 0, "", err
	}
	return version, fmt.Sprintf("secrets/%s/versions/%d", input.Name, version), nil
}

func (s *PostgresSecretStore) writeBoundedVersion(ctx context.Context, tx pgx.Tx, input SecretWrite, keyID string, lastVersion int) (string, error) {
	if _, err := s.keys.Encryptor(keyID); err != nil {
		return "", err
	}
	latest, err := s.latestEnabled(ctx, tx, input.Name, lastVersion)
	if err != nil {
		return "", err
	}
	duplicate := false
	if latest != nil {
		existingVal, err := openSecretRow(ctx, s.keys, *latest)
		if err != nil {
			return "", err
		}
		duplicate = existingVal == input.Value
	}
	version := lastVersion
	if !duplicate {
		v, _, err := s.appendVersion(ctx, tx, input, keyID)
		if err != nil {
			return "", err
		}
		version = v
	} else if input.Labels != nil {
		labelsJSON, err := json.Marshal(input.Labels)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET labels = $2::jsonb WHERE name = $1", s.table), input.Name, labelsJSON); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(
		ctx,
		fmt.Sprintf("DELETE FROM %s WHERE name = $1 AND version <= $2", s.versions),
		input.Name, version-MaxSecretVersions,
	); err != nil {
		return "", err
	}
	return fmt.Sprintf("secrets/%s/versions/%d", input.Name, version), nil
}

func (s *PostgresSecretStore) WriteSecret(ctx context.Context, input SecretWrite) (string, error) {
	name, err := validateSecretName(input.Name)
	if err != nil {
		return "", err
	}
	input.Name = name
	var versionName string
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		keyID, err := s.lockKey(ctx, tx, "SHARE")
		if err != nil {
			return err
		}
		if _, err := s.ensureSecret(ctx, tx, name); err != nil {
			return err
		}
		lastVersion, ok, err := s.lockSecret(ctx, tx, name)
		if err != nil {
			return err
		}
		if !ok {
			return &SecretNotFoundError{Message: fmt.Sprintf("secret %s does not exist", name)}
		}
		versionName, err = s.writeBoundedVersion(ctx, tx, input, keyID, lastVersion)
		return err
	})
	return versionName, err
}

func (s *PostgresSecretStore) AddSecretVersionIfExists(ctx context.Context, name, value string) (SecretVersionWriteResult, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return SecretVersionWriteResult{}, err
	}
	var out SecretVersionWriteResult
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		keyID, err := s.lockKey(ctx, tx, "SHARE")
		if err != nil {
			return err
		}
		lastVersion, ok, err := s.lockSecret(ctx, tx, validName)
		if err != nil {
			return err
		}
		if !ok {
			out = SecretVersionWriteResult{OK: false, Reason: "not_found"}
			return nil
		}
		versionName, err := s.writeBoundedVersion(ctx, tx, SecretWrite{Name: validName, Value: value}, keyID, lastVersion)
		if err != nil {
			return err
		}
		out = SecretVersionWriteResult{OK: true, VersionName: versionName}
		return nil
	})
	return out, err
}

func (s *PostgresSecretStore) AddSecretVersionKeepingLatest(ctx context.Context, name, value string) (SubscriptionSecretVersionResult, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return SubscriptionSecretVersionResult{}, err
	}
	var out SubscriptionSecretVersionResult
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		keyID, err := s.lockKey(ctx, tx, "SHARE")
		if err != nil {
			return err
		}
		lastVersion, ok, err := s.lockSecret(ctx, tx, validName)
		if err != nil {
			return err
		}
		if !ok {
			out = SubscriptionSecretVersionResult{OK: false, Reason: "not_found"}
			return nil
		}
		if _, err := s.keys.Encryptor(keyID); err != nil {
			return err
		}
		latest, err := s.latestEnabled(ctx, tx, validName, lastVersion)
		if err != nil {
			return err
		}
		changed := latest == nil
		if !changed {
			existingVal, err := openSecretRow(ctx, s.keys, *latest)
			if err != nil {
				return err
			}
			changed = existingVal != value
		}
		keepVersion := lastVersion
		var addedVersionName string
		if changed {
			v, vn, err := s.appendVersion(ctx, tx, SecretWrite{Name: validName, Value: value}, keyID)
			if err != nil {
				return err
			}
			keepVersion = v
			addedVersionName = vn
		}
		tag, err := tx.Exec(
			ctx,
			fmt.Sprintf("DELETE FROM %s WHERE name = $1 AND version < $2", s.versions),
			validName, keepVersion,
		)
		if err != nil {
			return err
		}
		out = SubscriptionSecretVersionResult{
			OK:          true,
			Changed:     changed,
			VersionName: addedVersionName,
			Destroyed:   int(tag.RowsAffected()),
		}
		return nil
	})
	return out, err
}

func (s *PostgresSecretStore) SecretExists(ctx context.Context, name string) (bool, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return false, err
	}
	var one int
	err = s.pool.QueryRow(ctx, fmt.Sprintf("SELECT 1 FROM %s WHERE name = $1", s.table), validName).Scan(&one)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *PostgresSecretStore) read(ctx context.Context, name, version string) (string, map[string]string, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return "", nil, err
	}
	if version == "" {
		version = "latest"
	}
	verNum, err := parseSecretVersion(version)
	if err != nil {
		return "", nil, err
	}
	var row versionRow
	var labelsBytes []byte
	err = s.pool.QueryRow(
		ctx,
		fmt.Sprintf(
			"SELECT v.name, v.version, v.key_id, v.ciphertext, v.enabled, s.labels FROM %s s JOIN %s v ON v.name = s.name AND v.version = COALESCE($2::integer, s.last_version) WHERE s.name = $1",
			s.table, s.versions,
		),
		validName, verNum,
	).Scan(&row.name, &row.version, &row.keyID, &row.ciphertext, &row.enabled, &labelsBytes)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil, &SecretNotFoundError{Message: fmt.Sprintf("secret %s version %s does not exist", validName, version)}
		}
		return "", nil, err
	}
	if !row.enabled {
		return "", nil, fmt.Errorf("secret %s version %s is disabled", validName, version)
	}
	val, err := openSecretRow(ctx, s.keys, row)
	if err != nil {
		return "", nil, err
	}
	labels := map[string]string{}
	if len(labelsBytes) > 0 {
		if err := json.Unmarshal(labelsBytes, &labels); err != nil {
			return "", nil, err
		}
	}
	return val, labels, nil
}

func (s *PostgresSecretStore) ReadSecret(ctx context.Context, name, version string) (string, error) {
	val, _, err := s.read(ctx, name, version)
	return val, err
}

func (s *PostgresSecretStore) ReadSecretWithLabels(ctx context.Context, name, version string) (string, map[string]string, error) {
	return s.read(ctx, name, version)
}

func (s *PostgresSecretStore) ArchiveSecret(ctx context.Context, name string) (int, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return 0, err
	}
	var disabled int
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		_, ok, err := s.lockSecret(ctx, tx, validName)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		tag, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET enabled = false WHERE name = $1 AND enabled", s.versions), validName)
		if err != nil {
			return err
		}
		disabled = int(tag.RowsAffected())
		return nil
	})
	return disabled, err
}

func (s *PostgresSecretStore) DeleteSecret(ctx context.Context, name string) (bool, error) {
	validName, err := validateSecretName(name)
	if err != nil {
		return false, err
	}
	tag, err := s.pool.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE name = $1", s.table), validName)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *PostgresSecretStore) ProvisionGatewayAuthSecret(ctx context.Context, gatewayID, _ string) (string, bool, error) {
	name, err := validateSecretName("gateway-auth-token-" + gatewayID)
	if err != nil {
		return "", false, err
	}
	created, err := s.ensureSecret(ctx, nil, name)
	if err != nil {
		return "", false, err
	}
	return "secrets/" + name, created, nil
}

func (s *PostgresSecretStore) Rotate(ctx context.Context) (int, error) {
	var rotated int
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := s.lockKey(ctx, tx, "UPDATE"); err != nil {
			return err
		}
		targetKeyID := s.keys.TargetKeyID()
		rows, err := tx.Query(
			ctx,
			fmt.Sprintf("SELECT name, version, key_id, ciphertext, enabled FROM %s WHERE key_id <> $1 FOR UPDATE", s.versions),
			targetKeyID,
		)
		if err != nil {
			return err
		}
		var pending []versionRow
		for rows.Next() {
			var r versionRow
			if err := rows.Scan(&r.name, &r.version, &r.keyID, &r.ciphertext, &r.enabled); err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		targetEnc, err := s.keys.Encryptor(targetKeyID)
		if err != nil {
			return err
		}
		for _, row := range pending {
			plain, err := openSecretRow(ctx, s.keys, row)
			if err != nil {
				return err
			}
			ct, err := sealSecretValue(ctx, targetEnc, row.name, row.version, plain)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(
				ctx,
				fmt.Sprintf("UPDATE %s SET key_id = $1, ciphertext = $2 WHERE name = $3 AND version = $4", s.versions),
				targetKeyID, ct, row.name, row.version,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf("UPDATE %s SET key_id = $1 WHERE singleton", s.activeKey), targetKeyID); err != nil {
			return err
		}
		rotated = len(pending)
		return nil
	})
	return rotated, err
}
