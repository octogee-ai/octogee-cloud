package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

const publicationRoot = ".migration-publications"

// The target may replace only its own unchanged pre-copy. A stale pin or a
// file name supplied by a tenant cannot grant permission to replace a tree.
type preCopyProof struct {
	Migration, Gateway, Pod, Slug string
	Workspace, Git                string
}

type treeEntryStamp struct {
	rel   string
	dev   uint64
	ino   uint64
	mode  fs.FileMode
	size  int64
	mtime time.Time
	ctime syscall.Timespec
}

type cachedTreeDigest struct {
	digest string
	stamps []treeEntryStamp
}

var treeDigestCountHook func(dir string)

func treeDigest(ctx context.Context, root, dir string) (string, error) {
	digest, _, err := treeDigestSnapshot(ctx, root, dir)
	return digest, err
}

func treeDigestSnapshot(ctx context.Context, root, dir string) (string, []treeEntryStamp, error) {
	if err := runtimerestore.AssertUserStorePath(root, dir); err != nil {
		return "", nil, err
	}
	if hook := treeDigestCountHook; hook != nil {
		hook(dir)
	}
	h := sha256.New()
	buf := make([]byte, 128*1024)
	var stamps []treeEntryStamp
	err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return errRefuseStage
			}
			fmt.Fprintf(h, "%q %d ", rel, info.Mode())
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				stamps = append(stamps, treeEntryStamp{
					rel:   rel,
					dev:   uint64(stat.Dev),
					ino:   stat.Ino,
					mode:  info.Mode(),
					size:  info.Size(),
					mtime: info.ModTime(),
					ctime: workspacegit.ChangeTime(stat),
				})
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return errRefuseStage
		}
		f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		actual, err := f.Stat()
		if err != nil || !actual.Mode().IsRegular() {
			return errRefuseStage
		}
		fmt.Fprintf(h, "%q %d %d ", rel, actual.Mode(), actual.Size())
		n, err := io.CopyBuffer(h, io.LimitReader(f, actual.Size()+1), buf)
		if err != nil || n != actual.Size() {
			return errRefuseStage
		}
		after, err := os.Lstat(file)
		if err != nil || !os.SameFile(actual, after) || actual.Mode() != after.Mode() || actual.Size() != after.Size() || !actual.ModTime().Equal(after.ModTime()) {
			return errRefuseStage
		}
		if stat, ok := after.Sys().(*syscall.Stat_t); ok {
			stamps = append(stamps, treeEntryStamp{
				rel:   rel,
				dev:   uint64(stat.Dev),
				ino:   stat.Ino,
				mode:  after.Mode(),
				size:  after.Size(),
				mtime: after.ModTime(),
				ctime: workspacegit.ChangeTime(stat),
			})
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return hex.EncodeToString(h.Sum(nil)), stamps, nil
}

func treeStampsMatch(ctx context.Context, root, dir string, stamps []treeEntryStamp) bool {
	if len(stamps) == 0 || runtimerestore.AssertUserStorePath(root, dir) != nil {
		return false
	}
	idx := 0
	errMismatch := errors.New("tree stamp mismatch")
	err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errMismatch
		}
		if idx >= len(stamps) {
			return errMismatch
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			return errMismatch
		}
		want := stamps[idx]
		idx++
		if rel != want.rel {
			return errMismatch
		}
		info, err := os.Lstat(file)
		if err != nil {
			return errMismatch
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errMismatch
		}
		if uint64(stat.Dev) != want.dev || stat.Ino != want.ino || info.Mode() != want.mode {
			return errMismatch
		}
		if rel != "." {
			if info.Size() != want.size || !info.ModTime().Equal(want.mtime) || workspacegit.ChangeTime(stat) != want.ctime {
				return errMismatch
			}
		}
		return nil
	})
	return err == nil && idx == len(stamps)
}

func publicationFile(root, slug, name string) (string, error) {
	if !identity.IsValidUsername(slug) {
		return "", errRefuseStage
	}
	path := filepath.Join(root, publicationRoot, slug, name)
	if err := runtimerestore.AssertUserStorePath(root, path); err != nil {
		return "", err
	}
	return path, nil
}

func writeReceipt(file string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	return atomicfile.WriteFileStrictAtomically(file, data, 0600)
}

func readReceipt(file string, value any) error {
	return readBoundedReceipt(file, value, 65536)
}

func readBoundedReceipt(file string, value any, limit int64) error {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return errRefuseStage
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(data)) != info.Size() {
		return errRefuseStage
	}
	return json.Unmarshal(data, value)
}

func (m *MigrationHTTPState) preCopyReceipt(ctx context.Context, root string, scope transferScope) (preCopyProof, error) {
	proof := preCopyProof{Migration: scope.migration, Gateway: m.GatewayID, Pod: m.LookupEnv("POD_UID"), Slug: scope.slug}
	if proof.Pod == "" || proof.Gateway == "" || !identity.IsValidUsername(scope.slug) || proof.Migration == "" {
		return proof, errRefuseStage
	}
	var err error
	proof.Workspace, err = treeDigest(ctx, root, filepath.Join(root, "customers", scope.slug))
	if err != nil {
		return proof, err
	}
	dir := filepath.Join(root, "git-metadata", scope.slug)
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		proof.Git, err = treeDigest(ctx, root, dir)
		if err != nil {
			return proof, err
		}
	}
	return proof, nil
}

// Directory identities are stable across same-filesystem renames. Recording
// them before the first rename lets a retry distinguish incomplete moves
// from unrelated files left by a new owner or by the runtime.
type directoryKey struct{ Device, Inode uint64 }

func dirKey(root, path string) (directoryKey, error) {
	if err := runtimerestore.AssertUserStorePath(root, path); err != nil {
		return directoryKey{}, err
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return directoryKey{}, nil
	}
	if err != nil || !st.IsDir() {
		return directoryKey{}, errRefuseStage
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return directoryKey{}, errRefuseStage
	}
	return directoryKey{uint64(stat.Dev), stat.Ino}, nil
}

type publishMove struct {
	Relative       string
	Before, After  directoryKey
	RetainedDigest string `json:",omitempty"`
}

func rosterDigest(claim transferClaim) [sha256.Size]byte {
	// Older staged publications predate this optional broker field. Keep
	// their receipt stable. stillCurrent compares the complete live claim.
	claim.roster.MattermostUserID = ""
	data, _ := json.Marshal([]any{claim.roster, claim.builderClaimedAt})
	return sha256.Sum256(data)
}

// Detached Shared agents can outlive a move to a Builder. Only the
// exact retired tree can re-enter the publication rollback journal.
type retiredAgent struct {
	Key                   directoryKey
	Store, Schema, Digest string
}

type retirement struct {
	sourcetransferstage.IdentityCustody
	Agents map[string]retiredAgent
}

func (tx *publication) returningAgent(claim transferClaim, rel string, before directoryKey) bool {
	mig := claim.roster.Migration
	if !claim.roster.BuilderToShared || claim.sameGateway || claim.builderClaimedAt != 0 || mig == nil || mig.SourceGatewayID == tx.Custody.GatewayID {
		return false
	}
	file, err := publicationFile(tx.root, tx.Slug, "retired.json")
	var retired retirement
	if err != nil || readReceipt(file, &retired) != nil || !retired.Valid() || retired.UID != tx.Custody.UID || retired.Epoch == nil ||
		*retired.Epoch >= mig.SourceEpoch || retired.PodUID != tx.Custody.PodUID || retired.GatewayID != tx.Custody.GatewayID ||
		retired.MigrationID == tx.Custody.MigrationID {
		return false
	}
	id := filepath.Base(rel)
	old, ok := retired.Agents[id]
	if !ok || old.Key != before || old.Digest == "" {
		return false
	}
	for _, a := range claim.roster.Anchors {
		if a.AgentID == id && a.StoreID == old.Store && a.Schema == old.Schema {
			if tx.retired == nil {
				tx.retired = map[string]string{}
			}
			tx.retired[rel] = old.Digest
			return true
		}
	}
	return false
}

type stageReceipt struct {
	Retained    *retainedCheckout       `json:",omitempty"`
	Routing     map[string]routingStart `json:"routing,omitempty"`
	Preserve    bool
	Attempt     string
	Manifest    [sha256.Size]byte
	Expedited   bool
	Authority   [sha256.Size]byte
	Custody     sourcetransferstage.IdentityCustody
	Slug, Phase string
	Moves       []publishMove
}

type publication struct {
	stageReceipt
	root, dir string
	current   func(context.Context) error
	prelaunch bool
	retired   map[string]string
	digests   map[directoryKey]cachedTreeDigest
}

func (tx *publication) treeDigest(ctx context.Context, dir string) (string, error) {
	key, err := dirKey(tx.root, dir)
	if err == nil && key.Inode != 0 && tx.digests != nil {
		if cached, ok := tx.digests[key]; ok && treeStampsMatch(ctx, tx.root, dir, cached.stamps) {
			return cached.digest, nil
		}
	}
	digest, stamps, err := treeDigestSnapshot(ctx, tx.root, dir)
	if err != nil {
		return "", err
	}
	if key.Inode != 0 && len(stamps) > 0 {
		if tx.digests == nil {
			tx.digests = make(map[directoryKey]cachedTreeDigest)
		}
		tx.digests[key] = cachedTreeDigest{digest: digest, stamps: stamps}
	}
	return digest, nil
}

// The isolated boot sequence initializes the configured roster's agent
// directories before shrinking the live roster to the prelaunch default.
// Only a current inbound Builder migration can own these placeholders.
func (m *MigrationHTTPState) prelaunchTarget(scope transferScope, c transferClaim) bool {
	migration := c.roster.Migration
	return m.finalCandidate != nil && m.Lifecycle != nil && m.Lifecycle.IsConfiguredUser(scope.slug) &&
		c.builderClaimedAt > 0 && !c.sameGateway && migration != nil && migration.ClaimStartedAt > 0 &&
		migration.MigrationID == scope.migration && migration.SourceGatewayID != "" && migration.SourceGatewayID != m.GatewayID
}

// Never replace a store, session, symlink, or even a generated file. The
// original empty directory travels through the ordinary rollback journal.
func (tx *publication) agentConflict(path string, want directoryKey) string {
	key, err := dirKey(tx.root, path)
	if err != nil || key != want || key.Inode == 0 {
		return "publish-agent-layout"
	}
	children, err := os.ReadDir(path)
	if err != nil || len(children) != 1 || children[0].Name() != "agent" || !children[0].IsDir() {
		return "publish-agent-layout"
	}
	files, err := os.ReadDir(filepath.Join(path, "agent"))
	if err != nil {
		return "publish-agent-layout"
	}
	if len(files) == 0 {
		return ""
	}
	conflict := "publish-agent-layout"
	for _, entry := range files {
		switch entry.Name() {
		case "openclaw-agent.sqlite":
			return "publish-agent-anchor"
		case "models.json":
			conflict = "publish-agent-catalog"
		}
	}
	return conflict
}

func (tx *publication) checkPreviousAgents(ctx context.Context) error {
	if err := tx.checkRetained(ctx, filepath.Join(tx.dir, "previous")); err != nil {
		return err
	}
	for rel, digest := range tx.retired {
		actual, err := tx.treeDigest(ctx, filepath.Join(tx.dir, "previous", rel))
		if err != nil || actual != digest {
			return errRefuseStage
		}
	}
	if tx.prelaunch {
		for i, move := range tx.Moves {
			if i < 2 || move.Before.Inode == 0 {
				continue
			}
			path := filepath.Join(tx.dir, "previous", move.Relative)
			if move.RetainedDigest != "" {
				key, err := dirKey(tx.root, path)
				if tx.Retained == nil || err != nil || key != move.Before {
					return errRefuseStage
				}
				digest, err := tx.treeDigest(ctx, path)
				if err != nil || digest != move.RetainedDigest {
					return errRefuseStage
				}
				continue
			}
			if tx.agentConflict(path, move.Before) != "" {
				return errRefuseStage
			}
		}
	}
	return nil
}

func (m *MigrationHTTPState) newPublication(ctx context.Context, scope transferScope, claim transferClaim, landing string, current func(context.Context) error) (_ *publication, result error) {
	phase := "publish"
	defer func() { m.syncFailure(phase, result) }()
	c := claim.custody
	if current == nil || !c.Valid() || c.Epoch != nil || c.GatewayID != m.GatewayID || c.MigrationID != scope.migration || c.PodUID != m.LookupEnv("POD_UID") || scope.mode != "final" {
		return nil, errRefuseStage
	}
	if err := current(ctx); err != nil {
		return nil, err
	}
	root := m.OpenClawDir
	if filepath.Dir(landing) != root || !strings.HasPrefix(filepath.Base(landing), ".migration-landing-") {
		return nil, errRefuseStage
	}
	if key, err := dirKey(root, landing); err != nil || key.Inode == 0 {
		return nil, errRefuseStage
	}
	slot, err := publicationFile(root, scope.slug, "publishing")
	if err != nil {
		return nil, err
	}
	tx := &publication{stageReceipt: stageReceipt{Custody: c, Authority: rosterDigest(claim), Slug: scope.slug, Phase: "files"}, root: root, dir: slot, current: current}
	tx.prelaunch = m.prelaunchTarget(scope, claim)
	dirs, err := publishDirs(scope, claim)
	if err != nil {
		return nil, err
	}
	if key, err := dirKey(root, filepath.Join(landing, dirs[1])); err != nil || key.Inode == 0 {
		return nil, errRefuseStage
	}
	if err := WriteMigratingInPin(filepath.Join(landing, "customers"), scope.slug, time.Now().UnixMilli()); err != nil {
		return nil, err
	}
	for i, rel := range dirs {
		// publishDirs orders workspace roots before agents. Validate the
		// retained checkout before admitting any detached agent identity.
		if i == 2 {
			phase = "publish-retained"
			if err := m.bindRetained(ctx, tx, scope, claim); err != nil {
				return nil, err
			}
			phase = "publish"
		}
		var retainedDigest string
		before, err := dirKey(root, filepath.Join(root, rel))
		if err != nil {
			return nil, err
		}
		after, err := dirKey(root, filepath.Join(landing, rel))
		if err != nil {
			return nil, err
		}
		if i > 0 && after.Inode == 0 {
			return nil, errRefuseStage
		}
		if i > 1 && before.Inode != 0 && m.bootstrapAgent(ctx, claim, rel) != nil {
			if !HasMountedMarker(filepath.Join(root, "customers"), scope.slug) && tx.returningAgent(claim, rel, before) {
				sum, err := tx.treeDigest(ctx, filepath.Join(root, rel))
				if err != nil || sum != tx.retired[rel] {
					return nil, errRefuseStage
				}
			} else if !tx.prelaunch {
				phase = "publish-agent-claim"
				return nil, errRefuseStage
			} else if reason := tx.agentConflict(filepath.Join(root, rel), before); reason != "" {
				retainedDigest, err = m.retainedAgentDigest(ctx, tx, claim, rel, landing)
				if err != nil {
					phase = reason
					return nil, errRefuseStage
				}
			}
		}
		tx.Moves = append(tx.Moves, publishMove{Relative: rel, Before: before, After: after, RetainedDigest: retainedDigest})
	}
	if tx.Retained == nil && (tx.Moves[0].Before.Inode != 0 || tx.Moves[1].Before.Inode != 0) {
		phase = "publish-precopy"
		file, err := publicationFile(root, scope.slug, "pre.json")
		if err != nil {
			return nil, err
		}
		var proof preCopyProof
		if err := readReceipt(file, &proof); err != nil {
			return nil, err
		}
		actual, err := m.preCopyReceipt(ctx, root, scope)
		if err != nil || actual != proof {
			return nil, errRefuseStage
		}
		phase = "publish"
	}
	if err := current(ctx); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(slot), 0700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(slot, 0700); err != nil {
		return nil, err
	}
	if err := os.Rename(landing, filepath.Join(slot, "incoming")); err != nil {
		_ = os.Remove(slot)
		return nil, err
	}
	if err := tx.mark("files"); err != nil {
		if reverse := os.Rename(filepath.Join(slot, "incoming"), landing); reverse != nil {
			return nil, errors.Join(err, reverse)
		}
		return nil, errors.Join(err, os.Remove(slot))
	}
	return tx, nil
}

func (tx *publication) mark(phase string) error {
	receipt := tx.stageReceipt
	receipt.Phase = phase
	if err := writeReceipt(filepath.Join(tx.dir, "intent.json"), receipt); err != nil {
		return err
	}
	tx.Phase = phase
	return nil
}

func (tx *publication) move(from, to string, key directoryKey) error {
	if key.Inode == 0 {
		return nil
	}
	actual, err := dirKey(tx.root, from)
	if err != nil || actual != key {
		return errRefuseStage
	}
	previous, err := dirKey(tx.root, to)
	if err != nil || previous.Inode != 0 {
		return errRefuseStage
	}
	if err := os.MkdirAll(filepath.Dir(to), 0700); err != nil {
		return err
	}
	return os.Rename(from, to)
}

func (tx *publication) install(ctx context.Context) error {
	if tx.Phase != "files" {
		return errRefuseStage
	}
	for _, entry := range tx.Moves {
		if err := tx.current(ctx); err != nil {
			return err
		}
		active := filepath.Join(tx.root, entry.Relative)
		if err := tx.move(active, filepath.Join(tx.dir, "previous", entry.Relative), entry.Before); err != nil {
			return err
		}
		if err := tx.move(filepath.Join(tx.dir, "incoming", entry.Relative), active, entry.After); err != nil {
			return err
		}
	}
	if err := tx.checkPreviousAgents(ctx); err != nil {
		return err
	}
	return tx.current(ctx)
}

// Rollback is legal only before runtime publication, or after detaching a
// newly admitted roster. After a patch may have committed, preserve custody.
func (tx *publication) rollback(ctx context.Context) error {
	if tx.Phase != "files" {
		return errRefuseStage
	}
	for _, entry := range slices.Backward(tx.Moves) {
		if err := tx.current(ctx); err != nil {
			return err
		}
		active := filepath.Join(tx.root, entry.Relative)
		actual, err := dirKey(tx.root, active)
		if err != nil {
			return err
		}
		if actual.Inode != 0 && actual == entry.After {
			if err := tx.move(active, filepath.Join(tx.dir, "incoming", entry.Relative), entry.After); err != nil {
				return err
			}
			actual = directoryKey{}
		}
		if actual.Inode == 0 {
			if err := tx.move(filepath.Join(tx.dir, "previous", entry.Relative), active, entry.Before); err != nil {
				return err
			}
		} else if actual != entry.Before {
			return errRefuseStage
		}
	}
	if err := tx.current(ctx); err != nil {
		return err
	}
	return os.RemoveAll(tx.dir)
}

func publishDirs(scope transferScope, claim transferClaim) ([]string, error) {
	if !identity.IsValidUsername(scope.slug) {
		return nil, errRefuseStage
	}
	dirs := []string{filepath.Join("git-metadata", scope.slug), filepath.Join("customers", scope.slug)}
	for _, anchor := range claim.roster.Anchors {
		if !sysconfig.AgentIDBelongsToConfigOwner(anchor.AgentID, scope.slug) {
			return nil, errRefuseStage
		}
		dirs = append(dirs, filepath.Join("agents", anchor.AgentID))
	}
	if len(dirs) < 3 {
		return nil, errRefuseStage
	}

	slices.Sort(dirs[2:])
	if len(slices.Compact(slices.Clone(dirs))) != len(dirs) {
		return nil, errRefuseStage
	}
	return dirs, nil
}

func (m *MigrationHTTPState) pendingPublication(ctx context.Context, scope transferScope, claim transferClaim, current func(context.Context) error) (*publication, error) {
	slot, err := publicationFile(m.OpenClawDir, scope.slug, "publishing")
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(slot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err := current(ctx); err != nil {
		return nil, err
	}
	tx := &publication{root: m.OpenClawDir, dir: slot, current: current}
	tx.prelaunch = m.prelaunchTarget(scope, claim)
	if err := readReceipt(filepath.Join(slot, "intent.json"), &tx.stageReceipt); err != nil {
		return nil, err
	}
	dirs, err := publishDirs(scope, claim)
	if err != nil || tx.Authority != rosterDigest(claim) || tx.Slug != scope.slug || tx.Custody.Epoch != nil || !tx.Custody.Equal(claim.custody) || tx.Custody.GatewayID != m.GatewayID || tx.Custody.PodUID != m.LookupEnv("POD_UID") || tx.Custody.MigrationID != scope.migration || len(dirs) != len(tx.Moves) {
		return nil, errRefuseStage
	}
	for i, d := range dirs {
		if tx.Moves[i].Relative != d || i > 0 && tx.Moves[i].After.Inode == 0 || i > 1 && tx.Moves[i].Before.Inode != 0 && !claim.sameGateway && !tx.prelaunch && !tx.returningAgent(claim, d, tx.Moves[i].Before) {
			return nil, errRefuseStage
		}
	}
	// An interrupted files phase may still need to move the original back.
	if tx.Phase != "files" {
		if err := tx.checkPreviousAgents(ctx); err != nil {
			return nil, err
		}
	}
	return tx, nil
}
