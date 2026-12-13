package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

var ErrLeaseLost = errors.New("lease is no longer held")

type LeaseLostError struct {
	UID string
}

func (e *LeaseLostError) Error() string {
	return fmt.Sprintf("lease on %s is no longer held", e.UID)
}

func (e *LeaseLostError) Is(target error) bool {
	return target == ErrLeaseLost
}

type CredentialStore interface {
	Read(ctx context.Context, uid, name string) (*types.ProvisioningCredential, error)
	Names(ctx context.Context, uid string) ([]string, error)
	Write(ctx context.Context, uid, name, value, leaseToken string) (int, error)
}

func EncryptCredential(key []byte, uid, name, plaintext string) (ciphertext, iv, tag []byte, err error) {
	if len(key) != 32 {
		return nil, nil, nil, fmt.Errorf("credential key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, nil, err
	}
	iv = make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, nil, nil, err
	}
	aad := []byte(uid + "/" + name)
	sealed := gcm.Seal(nil, iv, []byte(plaintext), aad)
	overhead := gcm.Overhead()
	split := len(sealed) - overhead
	return sealed[:split], iv, sealed[split:], nil
}

func DecryptCredential(key []byte, uid, name string, ciphertext, iv, tag []byte) (string, error) {
	if len(key) != 32 {
		return "", fmt.Errorf("credential key must be 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(iv) != gcm.NonceSize() {
		return "", fmt.Errorf("invalid iv length %d", len(iv))
	}
	combined := make([]byte, len(ciphertext)+len(tag))
	copy(combined, ciphertext)
	copy(combined[len(ciphertext):], tag)
	aad := []byte(uid + "/" + name)
	plain, err := gcm.Open(nil, iv, combined, aad)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

type PostgresCredentialStore struct {
	db  *Database
	key []byte
}

func NewPostgresCredentialStore(db *Database, key []byte) (*PostgresCredentialStore, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("credential key must be 32 bytes")
	}
	copied := make([]byte, 32)
	copy(copied, key)
	return &PostgresCredentialStore{db: db, key: copied}, nil
}

func (s *PostgresCredentialStore) Read(ctx context.Context, uid, name string) (*types.ProvisioningCredential, error) {
	var ciphertext, iv, tag []byte
	var version int
	err := s.db.Pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT ciphertext, iv, tag, version FROM %s WHERE uid = $1 AND name = $2`, s.db.Table("credentials")),
		uid, name,
	).Scan(&ciphertext, &iv, &tag, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	val, err := DecryptCredential(s.key, uid, name, ciphertext, iv, tag)
	if err != nil {
		return nil, err
	}
	return &types.ProvisioningCredential{
		Name:    name,
		Value:   val,
		Version: version,
	}, nil
}

func (s *PostgresCredentialStore) Names(ctx context.Context, uid string) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx,
		fmt.Sprintf(`SELECT name FROM %s WHERE uid = $1 ORDER BY name`, s.db.Table("credentials")),
		uid,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func (s *PostgresCredentialStore) Write(ctx context.Context, uid, name, value, leaseToken string) (int, error) {
	ciphertext, iv, tag, err := EncryptCredential(s.key, uid, name, value)
	if err != nil {
		return 0, err
	}
	t := s.db.Table
	var credVersion int
	err = s.db.Write(ctx, func(tx pgx.Tx, bumpVersion BumpVersionFunc) error {
		var ignored int
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 FOR UPDATE`, t("provisionings")), uid).Scan(&ignored); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return &LeaseLostError{UID: uid}
			}
			return err
		}
		var leaseOK int
		err := tx.QueryRow(ctx,
			fmt.Sprintf(`SELECT 1 FROM %s WHERE uid = $1 AND lease_token = $2 AND state = 'running' FOR UPDATE`, t("provisioning_work")),
			uid, leaseToken,
		).Scan(&leaseOK)
		if errors.Is(err, pgx.ErrNoRows) {
			return &LeaseLostError{UID: uid}
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			fmt.Sprintf(`INSERT INTO %[1]s (uid, name, ciphertext, iv, tag, version) VALUES ($1, $2, $3, $4, $5, 1)
         ON CONFLICT (uid, name) DO UPDATE SET ciphertext = EXCLUDED.ciphertext, iv = EXCLUDED.iv, tag = EXCLUDED.tag,
           version = %[1]s.version + 1
         RETURNING version`, t("credentials")),
			uid, name, ciphertext, iv, tag,
		).Scan(&credVersion); err != nil {
			return err
		}
		rv, err := bumpVersion(uid)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET resource_version = $2 WHERE uid = $1`, t("provisionings")), uid, rv)
		return err
	})
	if err != nil {
		return 0, err
	}
	return credVersion, nil
}
