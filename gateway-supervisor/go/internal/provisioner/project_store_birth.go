package provisioner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const birthMarker = ".octogee-project-store-birth"
const maxBirthMarker = 1 << 20

// Only a slug previously removed without a known UUID needs proof. Capture
// the prior namespaces before agents.create/config.patch: a stale anchor
// copied into a previously empty path must not count as a fresh store.
// Keep only hashes, never other tenants' schema names.
func (l *LifecycleService) prepareProjectBirths(ctx context.Context, root string, snap *BrokerUserSnapshot) error {
	return l.visitProjectBirths(root, snap, func(store, marker, generation string) error {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(store + suffix); err == nil {
				return nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		rows, err := l.mountAnchorOps.QueryPostgresStore(ctx, runtimerestore.PostgresAnchor{Schema: "pg_catalog"},
			`SELECT string_agg(encode(sha256(convert_to(nspname::text,'UTF8')),'hex'),',') AS inventory FROM $schema.pg_namespace`)
		if err != nil || len(rows) != 1 {
			return errRefuseStage
		}
		prior, _ := rows[0]["inventory"].(string)
		if prior == "" || len(prior)+65 > maxBirthMarker {
			return errRefuseStage
		}
		if err := os.MkdirAll(filepath.Dir(store), 0700); err != nil {
			return err
		}
		return atomicfile.WriteFileStrictAtomically(marker, []byte(birthTag(generation, prior)+"\n"+prior), 0600)
	})
}

// The broker challenge stays off disk. A copied, edited or stale receipt
// cannot grant a different store, even after a supervisor restart.
func birthTag(generation, payload string) string {
	mac := hmac.New(sha256.New, []byte(generation))
	mac.Write([]byte(payload))
	return fmt.Sprintf("%x", mac.Sum(nil))
}

// Bind once after PostgreSQL verification. Retries may present the same
// proof, but a retained file cannot be stamped with a later generation.
func (l *LifecycleService) projectStoreBirths(root string, snap *BrokerUserSnapshot, verified []fleetbroker.AgentAnchor) (map[string]string, error) {
	var proofs map[string]string
	err := l.visitProjectBirths(root, snap, func(store, marker, generation string) error {
		for _, a := range verified {
			if runtimerestore.AgentStorePath(root, a.AgentID) != store {
				continue
			}
			st, err := os.Lstat(marker)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || !st.Mode().IsRegular() || st.Size() > maxBirthMarker {
				return errRefuseStage
			}
			raw, err := os.ReadFile(marker)
			if err != nil {
				return err
			}
			bound := birthTag(generation, a.Schema+"/"+a.StoreID)
			if tag, prior, pending := strings.Cut(string(raw), "\n"); pending {
				if !hmac.Equal([]byte(tag), []byte(birthTag(generation, prior))) || strings.Contains(prior, fmt.Sprintf("%x", sha256.Sum256([]byte(a.Schema)))) {
					return nil
				}
				if err := atomicfile.WriteFileStrictAtomically(marker, []byte(bound), 0600); err != nil {
					return err
				}
			} else if !hmac.Equal(raw, []byte(bound)) {
				return nil
			}
			if proofs == nil {
				proofs = map[string]string{}
			}
			proofs[a.StoreID] = generation
			break
		}
		return nil
	})
	return proofs, err
}

func (l *LifecycleService) visitProjectBirths(root string, snap *BrokerUserSnapshot, visit func(store, marker, generation string) error) error {
	for _, p := range snap.ProjectAgents {
		if p.StoreGeneration == "" || !p.Active() {
			continue
		}
		if !identity.IsValidUsername(snap.Slug) || !identity.IsValidProjectID(p.ProjectID) {
			return errRefuseStage
		}
		store := runtimerestore.AgentStorePath(root, "octogee-"+snap.Slug+"-proj-"+p.ProjectID+"-coach")
		marker := filepath.Join(filepath.Dir(store), birthMarker)
		if err := runtimerestore.AssertUserStorePath(root, marker); err != nil {
			return err
		}
		l.projectBirthMu.Lock()
		err := visit(store, marker, p.StoreGeneration)
		l.projectBirthMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}
