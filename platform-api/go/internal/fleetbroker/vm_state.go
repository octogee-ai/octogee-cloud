package fleetbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"golang.org/x/sync/errgroup"
)

var (
	vmHomeCheckpointNameRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z\.tar\.gz$`)
	sha256HexRe            = regexp.MustCompile(`^[a-f0-9]{64}$`)
	gitCommitHexRe         = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

type VmHomeCheckpoint struct {
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	Sha256         string `json:"sha256"`
	InstanceID     string `json:"instanceId"`
	Generation     string `json:"generation"`
	CompletedAt    int64  `json:"completedAt"`
	Coverage       string `json:"coverage,omitempty"`
	WriterProtocol int    `json:"writerProtocol,omitempty"`
}

type VmHomeCheckpointError struct {
	Code    string
	Message string
}

func (e *VmHomeCheckpointError) Error() string {
	return e.Message
}

type VmHomeStore interface {
	Commit(ctx context.Context, checkpointPath, currentPath string, cp VmHomeCheckpoint) (VmHomeCheckpoint, error)
	ReadCurrent(ctx context.Context, currentPath string) (*VmHomeCheckpoint, error)
	Prune(ctx context.Context, checkpointsPrefix, currentName string, keep int) (int, error)
}

func VmHomeRoot(slug string) string {
	return "customers/" + slug + "/computer-home"
}

func VmHomeCheckpointsPrefix(slug string) string {
	return VmHomeRoot(slug) + "/checkpoints"
}

func VmHomeCheckpointPath(slug, name string) string {
	return VmHomeCheckpointsPrefix(slug) + "/" + name
}

func VmHomeCurrentPath(slug string) string {
	return VmHomeRoot(slug) + "/current.json"
}

func ValidVmHomeCheckpointName(val any) (string, bool) {
	s, ok := val.(string)
	if !ok || !vmHomeCheckpointNameRe.MatchString(s) {
		return "", false
	}
	return s, true
}

func ValidSha256(val any) (string, bool) {
	s, ok := val.(string)
	if !ok || !sha256HexRe.MatchString(s) {
		return "", false
	}
	return s, true
}

func VmHomePruneCandidates(checkpointsPrefix string, objectPaths []string, currentName string, keep int) ([]string, error) {
	if keep < 1 {
		return nil, errors.New("vm-home prune keep must be a positive integer")
	}
	prefix := checkpointsPrefix + "/"
	type entry struct {
		path string
		name string
	}
	var checkpoints []entry
	for _, p := range objectPaths {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		name := strings.TrimPrefix(p, prefix)
		if !vmHomeCheckpointNameRe.MatchString(name) {
			continue
		}
		checkpoints = append(checkpoints, entry{path: p, name: name})
	}
	sort.Slice(checkpoints, func(i, j int) bool {
		return checkpoints[i].name > checkpoints[j].name
	})
	var candidates []string
	for idx, c := range checkpoints {
		if idx >= keep && currentName != "" && c.name < currentName {
			candidates = append(candidates, c.path)
		}
	}
	return candidates, nil
}

type BlobVmHomeStore struct {
	Blobs BlobStore
}

func parseCurrentPointer(raw []byte, currentPath string) (*VmHomeCheckpoint, error) {
	var cp VmHomeCheckpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil, &VmHomeCheckpointError{Code: "current_pointer_corrupt", Message: "vm-home pointer " + currentPath + " is not JSON"}
	}
	if !vmHomeCheckpointNameRe.MatchString(cp.Name) || !sha256HexRe.MatchString(cp.Sha256) || cp.Size <= 0 || cp.Size > 4<<30 || cp.InstanceID == "" || cp.CompletedAt <= 0 || cp.WriterProtocol != 0 && cp.WriterProtocol != 2 && cp.WriterProtocol != 3 || cp.Coverage != "" && cp.Coverage != "builder-home-v2" {
		return nil, &VmHomeCheckpointError{Code: "current_pointer_corrupt", Message: "vm-home pointer " + currentPath + " is not a checkpoint record"}
	}
	return &cp, nil
}

func (s *BlobVmHomeStore) Commit(ctx context.Context, checkpointPath, currentPath string, cp VmHomeCheckpoint) (VmHomeCheckpoint, error) {
	meta, err := s.Blobs.Metadata(ctx, checkpointPath)
	if err != nil {
		if errors.Is(err, ErrBlobNotFound) {
			return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "checkpoint_not_uploaded", Message: "vm-home checkpoint " + checkpointPath + " is not in the bucket"}
		}
		return VmHomeCheckpoint{}, err
	}
	actualSize, _ := strconv.ParseInt(meta.Size, 10, 64)
	if actualSize != cp.Size {
		return VmHomeCheckpoint{}, &VmHomeCheckpointError{
			Code:    "checkpoint_size_mismatch",
			Message: fmt.Sprintf("vm-home checkpoint %s is %s bytes, commit claims %d", checkpointPath, meta.Size, cp.Size),
		}
	}
	if !generationRe.MatchString(meta.Generation) {
		return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "checkpoint_generation_invalid", Message: "vm-home checkpoint " + checkpointPath + " has an invalid generation"}
	}
	cp.Generation = meta.Generation

	for attempt := 0; attempt < 5; attempt++ {
		ifGenMatch := "0"
		existing, err := s.Blobs.Download(ctx, currentPath)
		if err != nil {
			return VmHomeCheckpoint{}, err
		}
		if existing != nil {
			if existing.Revision == "" {
				return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "current_pointer_corrupt", Message: "vm-home pointer " + currentPath + " has no generation"}
			}
			cur, err := parseCurrentPointer(existing.Bytes, currentPath)
			if err != nil {
				return VmHomeCheckpoint{}, err
			}
			if cur.Name > cp.Name {
				return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "checkpoint_stale", Message: "vm-home checkpoint precedes current"}
			}
			if cur.Name == cp.Name {
				if cur.Size != cp.Size || cur.Sha256 != cp.Sha256 || cur.InstanceID != cp.InstanceID || cur.Generation != cp.Generation {
					return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "checkpoint_conflict", Message: "vm-home checkpoint was committed with different content or provenance"}
				}
				return *cur, nil
			}
			ifGenMatch = existing.Revision
		}
		encoded, _ := json.Marshal(cp)
		err = s.Blobs.Save(ctx, currentPath, encoded, "application/json", ifGenMatch)
		if err == nil {
			return cp, nil
		}
		if !errors.Is(err, ErrBlobPreconditionFailed) {
			return VmHomeCheckpoint{}, err
		}
	}
	return VmHomeCheckpoint{}, &VmHomeCheckpointError{Code: "checkpoint_commit_conflict", Message: "vm-home pointer kept changing during commit"}
}

func (s *BlobVmHomeStore) ReadCurrent(ctx context.Context, currentPath string) (*VmHomeCheckpoint, error) {
	obj, err := s.Blobs.Download(ctx, currentPath)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, nil
	}
	return parseCurrentPointer(obj.Bytes, currentPath)
}

func (s *BlobVmHomeStore) Prune(ctx context.Context, checkpointsPrefix, currentName string, keep int) (int, error) {
	paths, err := s.Blobs.ListPrefix(ctx, checkpointsPrefix+"/")
	if err != nil {
		return 0, err
	}
	candidates, err := VmHomePruneCandidates(checkpointsPrefix, paths, currentName, keep)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(8)
	for _, p := range candidates {
		eg.Go(func() error {
			return s.Blobs.Delete(egCtx, p, "")
		})
	}
	if err := eg.Wait(); err != nil {
		return 0, err
	}
	return len(candidates), nil
}

func VmCheckpointCursor(runtime *platformstate.FleetRegistryRecord, instanceID string) string {
	if instanceID == "" || runtime == nil || runtime.Runtime == nil || *runtime.Runtime != "gce-vm" {
		return ""
	}
	if vmID, _ := runtime.VM["instanceId"].(string); vmID != instanceID {
		return ""
	}
	reqAt, compAt := vmCheckpointSignal(runtime.VMHome)
	if reqAt == nil {
		compAt = nil
	}
	returnOpID := runtime.VMHome["returnOperationId"]
	raw, _ := json.Marshal([]any{runtime.GatewayID, instanceID, []any{returnOpID, reqAt, compAt}})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
