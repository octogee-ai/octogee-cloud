package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type sharedUnmount struct {
	MigrationID string   `json:"migrationId"`
	Slug        string   `json:"slug"`
	Pod         string   `json:"podUid"`
	Agents      []string `json:"agentIds"`
}

func sharedMarker(root, dir string, parts ...string) string {
	encoded, _ := json.Marshal(parts)
	return filepath.Join(root, dir, fmt.Sprintf("%x", sha256.Sum256(encoded)))
}

func (m *MigrationHTTPState) handleErasure(w http.ResponseWriter, r *http.Request, env *SignedMigrationEnvelope) {
	reject := func() {
		writeJSON(w, 400, map[string]string{"error": "invalid Shared user erasure coverage or pod identity"})
	}
	coverage := asMap(env.Parsed["agentStoreErasure"])
	pod, _ := coverage["podUid"].(string)
	ids, ok := coverage["agentIds"].([]any)
	durable, present := coverage["durableSource"]
	l := m.Lifecycle
	if !ok || len(ids) > 512 || pod == "" || m.LookupEnv == nil || pod != m.LookupEnv("POD_UID") || present && durable != true || l == nil || l.Isolated || l.BuilderSlug != "" || l.GatewayID != m.GatewayID || !strings.HasPrefix(m.GatewayID, "shared-") || !identity.IsValidUsername(env.Slug) || env.MigrationID == "" {
		reject()
		return
	}
	proof := sharedUnmount{MigrationID: env.MigrationID, Slug: env.Slug, Pod: pod, Agents: make([]string, len(ids))}
	for i, raw := range ids {
		id, _ := raw.(string)
		if !sysconfig.AgentIDBelongsToSlug(id, env.Slug) {
			reject()
			return
		}
		proof.Agents[i] = id
	}
	slices.Sort(proof.Agents)
	if len(slices.Compact(proof.Agents)) != len(ids) {
		reject()
		return
	}
	mounted, err := l.eraseShared(r.Context(), proof, present)
	if err != nil {
		if m.Log != nil {
			m.Log(fmt.Sprintf("Shared unmount %s failed: %v", env.Slug, err))
		}
		writeJSON(w, 500, map[string]string{"error": "unmount failed", "message": "Shared user erasure did not confirm exact Native agent cleanup"})
		return
	}
	writeJSON(w, 200, map[string]any{"migrationId": env.MigrationID, "slug": env.Slug, "agentStoreErasure": coverage, "unmounted": mounted})
}

func (e sharedUnmount) checkRoster(config map[string]any, removed bool) error {
	if asMap(config["agents"]) == nil {
		return errUnconfirmed
	}
	for _, id := range sysconfig.AgentIDsFromConfigMap(config) {
		if sysconfig.AgentIDBelongsToSlug(id, e.Slug) && (removed || !slices.Contains(e.Agents, id)) {
			return errUnconfirmed
		}
	}
	return nil
}

// The signed roster limits the local inventory. Only paths found in the
// local agents directory are candidates for removal.
func (e sharedUnmount) localAgents(root string, removed bool) ([]string, error) {
	agents := filepath.Join(root, "agents")
	if err := runtimerestore.AssertUserStorePath(root, agents); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(agents)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		id := entry.Name()
		if !sysconfig.AgentIDBelongsToSlug(id, e.Slug) {
			continue
		}
		if !entry.IsDir() || !slices.Contains(e.Agents, id) {
			return nil, errUnconfirmed
		}
		path := runtimerestore.AgentStorePath(root, id)
		if err := runtimerestore.AssertUserStorePath(root, path); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		if removed {
			if err := (configPreflight{dir: root}).checkStore(id); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}

func (e sharedUnmount) confirm(ctx context.Context, l *LifecycleService, root string) error {
	if l.LookupEnv("POD_UID") != e.Pod || slices.Contains(l.Runtime.MountedUsers(), e.Slug) || HasMountedMarker(l.CustomersDir, e.Slug) {
		return errUnconfirmed
	}
	if _, err := e.localAgents(root, true); err != nil {
		return err
	}
	data, err := os.ReadFile(l.OpenClawConfig)
	if err != nil {
		return err
	}
	var cfg map[string]any
	if json.Unmarshal(data, &cfg) != nil || e.checkRoster(cfg, true) != nil {
		return errUnconfirmed
	}
	return e.checkApplied(ctx, l, true)
}

func (e sharedUnmount) checkApplied(ctx context.Context, l *LifecycleService, removed bool) error {
	cfg, err := l.RPC.ConfigGet(ctx)
	if err != nil {
		return err
	}
	if cfg.ConfigRevisionHash == "" || cfg.ConfigRevisionHash != cfg.AppliedConfigHash {
		return errUnconfirmed
	}
	return e.checkRoster(asMap(cfg.Config), removed)
}

func createOnce(root, file string, data []byte) error {
	if err := runtimerestore.AssertUserStorePath(root, file); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		st, err := os.Lstat(file)
		if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(data)) {
			return errUnconfirmed
		}
		old, err := os.ReadFile(file)
		if err == nil && slices.Equal(old, data) {
			return nil
		}
		return errUnconfirmed
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

const sharedReceiptDir = ".shared-durable-unmounts"

func (l *LifecycleService) sharedUnmountRoot() string {
	if l.LookupEnv("OPENCLAW_STATE_DIR") != "" {
		return runtimerestore.OpenClawStateRoot(l.LookupEnv)
	}
	return l.OpenClawDir
}

func (l *LifecycleService) eraseShared(ctx context.Context, e sharedUnmount, durable bool) (bool, error) {
	slug := e.Slug
	if l.LookupEnv == nil || l.LookupEnv("POD_UID") != e.Pod || l.RPC == nil || l.Runtime == nil || !l.beginEviction(slug) {
		return false, errRefuseStage
	}
	defer l.endEviction(slug)
	l.Runtime.BeginSlugProvisioning(slug)
	defer l.Runtime.FinishSlugProvisioning(slug)
	root := l.sharedUnmountRoot()
	receipt := sharedMarker(root, sharedReceiptDir, e.MigrationID, slug, e.Pod)
	saved, _ := json.Marshal(e)
	if durable {
		if err := runtimerestore.AssertUserStorePath(root, receipt); err != nil {
			return false, err
		}
		var got, expected map[string]any
		if err := readReceipt(receipt, &got); err == nil {
			if json.Unmarshal(saved, &expected) != nil || !reflect.DeepEqual(got, expected) {
				return false, errUnconfirmed
			}
			return false, e.confirm(ctx, l, root)
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if err := os.MkdirAll(filepath.Dir(receipt), 0700); err != nil {
			return false, err
		}
		probe, err := os.CreateTemp(filepath.Dir(receipt), ".probe-")
		if err != nil {
			return false, err
		}
		if err := errors.Join(probe.Close(), os.Remove(probe.Name())); err != nil {
			return false, err
		}
	}
	for _, parent := range append(slices.Clone(departedUserGitStateRoots), "customers", "customer-keys", ".octogee-migration-activation") {
		if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, filepath.Join(l.OpenClawDir, parent, slug)); err != nil {
			return false, err
		}
	}
	customer := filepath.Join(l.CustomersDir, slug)
	_, statErr := os.Lstat(customer)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return false, statErr
	}
	wasMounted := statErr == nil || slices.Contains(l.Runtime.MountedUsers(), slug)
	if _, err := e.localAgents(root, false); err != nil {
		return false, err
	}
	if err := e.checkApplied(ctx, l, false); err != nil {
		return false, err
	}
	if l.ConfigCache != nil {
		l.ConfigCache.Invalidate()
		defer l.ConfigCache.Invalidate()
	}
	if err := l.removeSlugConfig(ctx, slug); err != nil {
		return false, err
	}
	for _, agent := range e.Agents {
		if err := l.RPC.AgentsDetach(ctx, agent); err != nil && !IsAgentNotFoundRPCError(err) {
			return false, err
		}
	}
	if err := e.checkApplied(ctx, l, true); err != nil {
		return false, err
	}
	localIDs, err := e.localAgents(root, false)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if l.LookupEnv("POD_UID") != e.Pod {
		return false, errUnconfirmed
	}
	if runtime.GOOS == "linux" {
		if err := e.checkWriters("/proc", root); err != nil {
			return false, err
		}
	}
	if len(e.Agents) > 0 {
		marker := sharedMarker(root, ".released-shared-runtime", e.Pod, slug)
		if err := createOnce(root, marker, []byte("released\n")); err != nil {
			return false, err
		}
	}
	if err := RemoveDepartedUserFileState(l.OpenClawDir, slug, l.Log); err != nil {
		return false, err
	}
	if err := runtimerestore.AssertUserStorePath(l.OpenClawDir, filepath.Join(l.OpenClawDir, "customer-keys", slug, "id_ed25519.pub")); err != nil {
		return false, err
	}
	if l.Broker != nil && l.Broker.Base != nil {
		if key := prestopflush.ReadLocalUserPubKey(l.OpenClawDir, slug); key != "" {
			if _, err := l.Broker.Base.ReleaseGitKey(ctx, slug, key); err != nil {
				l.Log("Shared user Git key release failed during erasure")
			}
		}
	}
	for _, parent := range []string{"customer-keys", ".octogee-migration-activation"} {
		if err := os.RemoveAll(filepath.Join(l.OpenClawDir, parent, slug)); err != nil {
			return false, err
		}
	}
	if len(localIDs) > 0 {
		agents, err := os.OpenRoot(filepath.Join(root, "agents"))
		if err != nil {
			return false, err
		}
		defer agents.Close()
		for _, id := range localIDs {
			if err := agents.RemoveAll(id); err != nil {
				return false, err
			}
		}
	}
	l.forgetEvicted(slug)
	if err := e.confirm(ctx, l, root); err != nil {
		return false, err
	}
	if durable {
		if err := createOnce(root, receipt, saved); err != nil {
			return false, err
		}
	}
	return wasMounted, nil
}
