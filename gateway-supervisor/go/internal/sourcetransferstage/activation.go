package sourcetransferstage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const activationDir = ".octogee-migration-activation"
const activationFile = "activation.json"

// SharedActivation pins the manifest before detach or roster publication.
// The original identities stay in this record across interrupted retries.
type SharedActivation struct {
	workspace  WorkspacePlan
	manifest   map[string]any
	identities WorkspaceIdentities
}

func loadActivation(root, slug string) (map[string]any, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errIdentity
	}
	path := filepath.Join(root, activationDir, slug, activationFile)
	f, info, err := handoffFile(root, path, maxActivationBytes)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil, errIdentity
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, errIdentity
	}
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return nil, errIdentity
	}
	return v, nil
}

func (a *SharedActivation) save(root string) (TransferSource, error) {
	path := filepath.Join(root, activationDir, a.workspace.Slug, activationFile)
	if err := runtimerestore.AssertUserStorePath(root, path); err != nil {
		return TransferSource{}, err
	}
	return writeActivationManifest(root, a.workspace.Slug, a.manifest)
}

func (a *SharedActivation) validate() error {
	p, v := &a.workspace, a.manifest
	if !identity.IsValidUsername(p.Slug) || v["slug"] != p.Slug || v["version"] != float64(2) || p.Current == nil || !p.Custody.Valid() {
		return errIdentity
	}
	if fp, ok := v["appliedFingerprint"].(string); !ok || fp == "" {
		return errIdentity
	}
	projects, ok := v["projectAgents"].([]any)
	if !ok || len(projects)+1 > len(p.Agents) {
		return errIdentity
	}
	roster := map[string]bool{}
	for _, id := range p.Agents {
		roster[id] = true
	}
	p.Agents = nil
	p.Private = map[string]bool{}
	var base string
	for i, raw := range append([]any{v}, projects...) {
		section, _ := raw.(map[string]any)
		id, _ := section["agentId"].(string)
		account := expectedProjectAccountID(p.Slug, id)
		if i == 0 {
			if id != "octogee-"+p.Slug+"-coach" {
				return errIdentity
			}
			account = p.Slug + "-coach"
		}
		if !roster[id] || account == "" || section["accountId"] != account {
			return errIdentity
		}
		delete(roster, id)
		agent, _ := section["agent"].(map[string]any)
		bindings, _ := section["bindings"].([]any)
		normalized, err := validateManifestAgent(agent, section["mattermostAccount"], bindings, p.Slug, id, account)
		if err != nil {
			return err
		}
		section["bindings"] = normalized["bindings"]
		path, _ := agent["workspace"].(string)
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return errIdentity
		}
		if i == 0 {
			base = path
			if filepath.Base(base) != p.Slug || filepath.Base(filepath.Dir(base)) != "customers" ||
				p.Custody.Epoch != nil && base != filepath.Join(p.Root, "customers", p.Slug) {
				return errIdentity
			}
		} else {
			project := identity.ParseAgentID(id).Project
			switch path {
			case filepath.Join(base, ".system", "project-coaches", project):
				p.Private[id] = true
			case filepath.Join(base, "projects", project):
			default:
				return errIdentity
			}
		}
		p.Agents = append(p.Agents, id)
	}
	return nil
}

func (a *SharedActivation) readWitness(key string, custody IdentityCustody) error {
	raw, err := json.Marshal(a.manifest[key])
	if err != nil {
		return err
	}
	var witness WorkspaceIdentities
	if err := json.Unmarshal(raw, &witness); err != nil {
		return err
	}
	p := a.workspace
	p.Custody = custody
	if _, err := p.validatedFiles(witness); err != nil {
		return err
	}
	a.identities = witness
	return nil
}

func (a *SharedActivation) capture(ctx context.Context, key string) error {
	witness, err := a.workspace.Capture(ctx)
	if err != nil {
		return err
	}
	a.identities = witness
	raw, err := json.Marshal(witness)
	if err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	a.manifest[key] = fields
	return nil
}

func (a *SharedActivation) Current(ctx context.Context) error {
	if err := a.workspace.Current(ctx); err != nil {
		return err
	}
	v, err := loadActivation(a.workspace.Root, a.workspace.Slug)
	if err != nil || !reflect.DeepEqual(v, a.manifest) {
		return errIdentity
	}
	return nil
}

func (a *SharedActivation) Restore(ctx context.Context) error {
	p := a.workspace
	p.Current = a.Current
	return p.Restore(ctx, a.identities)
}

func CaptureSharedSource(ctx context.Context, plan WorkspacePlan, stage, configPath string) (*SharedActivation, error) {
	if plan.Custody.Epoch == nil || plan.Current == nil {
		return nil, errIdentity
	}
	if err := plan.Current(ctx); err != nil {
		return nil, err
	}
	v, err := loadActivation(plan.Root, plan.Slug)
	retained := !errors.Is(err, os.ErrNotExist)
	if !retained {
		if err := validateSourceConfigFiles(plan.Root, configPath); err != nil {
			return nil, err
		}
		exported, err := exportActivationManifestWithSecret(configPath, plan.Root, plan.Slug)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(exported)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	a := &SharedActivation{workspace: plan, manifest: v}
	if err := a.validate(); err != nil {
		return nil, err
	}
	if _, found := v["targetWorkspaceIdentities"]; found {
		return nil, errIdentity
	}
	if retained {
		if err := a.readWitness("sourceWorkspaceIdentities", plan.Custody); err != nil {
			return nil, err
		}
	} else {
		if err := a.capture(ctx, "sourceWorkspaceIdentities"); err != nil {
			return nil, err
		}
		if _, err := a.save(plan.Root); err != nil {
			return nil, err
		}
	}
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	if _, err := a.save(stage); err != nil {
		return nil, err
	}
	return a, nil
}

// CaptureSharedTarget records its own staged identities. A retry can reuse
// them only with the identical original manifest, pod, uid and migration.
func CaptureSharedTarget(ctx context.Context, plan WorkspacePlan, retainedRoot string, source IdentityCustody) (*SharedActivation, error) {
	if plan.Custody.Epoch != nil || plan.Current == nil || source.Epoch == nil || source.UID != plan.Custody.UID ||
		source.MigrationID != plan.Custody.MigrationID || !source.Valid() {
		return nil, errIdentity
	}
	if err := plan.Current(ctx); err != nil {
		return nil, err
	}
	incoming, err := loadActivation(plan.Root, plan.Slug)
	if err != nil {
		return nil, err
	}
	if _, found := incoming["targetWorkspaceIdentities"]; found {
		return nil, errIdentity
	}
	a := &SharedActivation{workspace: plan, manifest: incoming}
	if err := a.validate(); err != nil {
		return nil, err
	}
	if err := a.readWitness("sourceWorkspaceIdentities", source); err != nil {
		return nil, err
	}
	previous, err := loadActivation(retainedRoot, plan.Slug)
	if errors.Is(err, os.ErrNotExist) {
		if err := a.capture(ctx, "targetWorkspaceIdentities"); err != nil {
			return nil, err
		}
		if _, err := a.save(retainedRoot); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else {
		original := maps.Clone(previous)
		delete(original, "targetWorkspaceIdentities")
		if !reflect.DeepEqual(original, incoming) {
			return nil, errIdentity
		}
		a.manifest = previous
		if err := a.readWitness("targetWorkspaceIdentities", plan.Custody); err != nil {
			return nil, err
		}
	}
	if _, err := a.save(plan.Root); err != nil {
		return nil, err
	}
	a.workspace.Root = retainedRoot
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *SharedActivation) TransferSource(stage string) TransferSource {
	return TransferSource{Cwd: stage, Path: filepath.Join(activationDir, a.workspace.Slug, activationFile)}
}

func ExportPortableCodex(ctx context.Context, sources []TransferSource, stage string, log func(string)) error {
	_, err := exportCodexSnapshots(ctx, sources, stage, StageOptions{Log: log})
	return err
}

// RecoverSharedActivation resumes from an immutable identity capture. It
// never recaptures workspace files that roster admission may have changed.
func RecoverSharedActivation(ctx context.Context, plan WorkspacePlan) (*SharedActivation, error) {
	if plan.Current == nil || !plan.Custody.Valid() {
		return nil, errIdentity
	}
	if err := plan.Current(ctx); err != nil {
		return nil, err
	}
	v, err := loadActivation(plan.Root, plan.Slug)
	if err != nil {
		return nil, err
	}
	a := &SharedActivation{workspace: plan, manifest: v}
	if err := a.validate(); err != nil {
		return nil, err
	}
	key := "targetWorkspaceIdentities"
	if plan.Custody.Epoch != nil {
		if _, ok := v[key]; ok {
			return nil, errIdentity
		}
		key = "sourceWorkspaceIdentities"
	}
	if err := a.readWitness(key, plan.Custody); err != nil {
		return nil, err
	}
	return a, a.Current(ctx)
}

func (a *SharedActivation) Roster(ctx context.Context) (map[string]string, error) {
	if err := a.Current(ctx); err != nil {
		return nil, err
	}
	return a.workspace.paths()
}

func (a *SharedActivation) Fingerprint(expedited bool) string {
	fp, _ := a.manifest["appliedFingerprint"].(string)
	if expedited {
		return pendingImportAppliedFingerprint(fp)
	}
	return fp
}

func (a *SharedActivation) Complete(ctx context.Context) error {
	if err := a.Current(ctx); err != nil {
		return err
	}
	file := filepath.Join(a.workspace.Root, activationDir, a.workspace.Slug, activationFile)
	return os.Remove(file)
}

// SourceReceipt identifies the claimed source, never the target. Callers
// must still match the source uid, assignment epoch and migration to broker
// authority, and validate every file against the configured agent roster.
func SourceReceipt(stage, slug string) (IdentityCustody, error) {
	v, err := loadActivation(stage, slug)
	if err != nil {
		return IdentityCustody{}, err
	}
	raw, err := json.Marshal(v["sourceWorkspaceIdentities"])
	if err != nil {
		return IdentityCustody{}, err
	}
	var source IdentityCustody
	if json.Unmarshal(raw, &source) != nil || !source.Valid() || source.Epoch == nil {
		return IdentityCustody{}, errIdentity
	}
	return source, nil
}
func (a *SharedActivation) Digest() [sha256.Size]byte {
	data, _ := json.Marshal(a.manifest)
	return sha256.Sum256(data)
}

// RetireSource clears only the captured source receipt for this handoff.
// An imported activation can contain the same migration ID on another Pod.
func RetireSource(root, slug string, want IdentityCustody) error {
	got, err := SourceReceipt(root, slug)
	if err != nil || !got.Equal(want) {
		return errIdentity
	}
	return os.Remove(filepath.Join(root, activationDir, slug, activationFile))
}

// TargetReceipt identifies a target-captured activation envelope written by
// CaptureSharedTarget, never a source-only receipt.
func TargetReceipt(root, slug string) (IdentityCustody, error) {
	v, err := loadActivation(root, slug)
	if err != nil {
		return IdentityCustody{}, err
	}
	raw, err := json.Marshal(v["targetWorkspaceIdentities"])
	if err != nil {
		return IdentityCustody{}, err
	}
	var target IdentityCustody
	if json.Unmarshal(raw, &target) != nil || !target.Valid() || target.Epoch != nil {
		return IdentityCustody{}, errIdentity
	}
	return target, nil
}

// RetireTarget clears only a target-captured activation envelope for this target pod.
func RetireTarget(root, slug string, want IdentityCustody) error {
	got, err := TargetReceipt(root, slug)
	if err != nil || !got.Equal(want) {
		return errIdentity
	}
	return os.Remove(filepath.Join(root, activationDir, slug, activationFile))
}
