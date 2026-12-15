package sourcetransferstage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

const identityByteLimit = 4 << 20
const identityFile = "IDENTITY.md"

var errIdentity = errors.New("workspace identity or custody changed")
var identityKey = regexp.MustCompile("^[A-Za-z0-9_.:-]{1,200}$")

// IdentityCustody captures a source epoch or a target migration. A target
// must capture its own workspace before the roster can modify any files.
type IdentityCustody struct {
	MigrationID string `json:"migrationId"`
	UID         string `json:"uid"`
	GatewayID   string `json:"gatewayId"`
	PodUID      string `json:"podUid"`
	Epoch       *int64 `json:"epoch,omitempty"`
}

func (c IdentityCustody) Valid() bool {
	return identityKey.MatchString(c.MigrationID) && identityKey.MatchString(c.UID) && identityKey.MatchString(c.GatewayID) &&
		identityKey.MatchString(c.PodUID) && (c.Epoch == nil || *c.Epoch >= 0 && *c.Epoch < 1<<53)
}
func (c IdentityCustody) Equal(other IdentityCustody) bool {
	if !c.Valid() || !other.Valid() || (c.Epoch == nil) != (other.Epoch == nil) || c.Epoch != nil && *c.Epoch != *other.Epoch {
		return false
	}
	c.Epoch, other.Epoch = nil, nil
	return c == other
}

type capturedFile struct {
	AgentID string  `json:"agentId"`
	Content *string `json:"content"`
	SHA256  *string `json:"sha256"`
}

// Preserve the distinction between an explicit null (absent identity) and
// a malformed record that omitted one or both required fields.
func (f *capturedFile) UnmarshalJSON(raw []byte) error {
	type wire capturedFile
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields["content"] == nil || fields["sha256"] == nil {
		return errIdentity
	}
	return json.Unmarshal(raw, (*wire)(f))
}

func (f capturedFile) bytes() ([]byte, error) {
	if f.Content == nil && f.SHA256 == nil {
		return nil, nil
	}
	if f.Content == nil || f.SHA256 == nil || len(*f.Content) > base64.StdEncoding.EncodedLen(identityByteLimit) {
		return nil, errIdentity
	}
	data, err := base64.StdEncoding.Strict().DecodeString(*f.Content)
	if err != nil || len(data) > identityByteLimit || base64.StdEncoding.EncodeToString(data) != *f.Content {
		return nil, errIdentity
	}
	sum := sha256.Sum256(data)
	if *f.SHA256 != hex.EncodeToString(sum[:]) {
		return nil, errIdentity
	}
	return data, nil
}

type WorkspaceIdentities struct {
	IdentityCustody
	Files []capturedFile `json:"files"`
}

// WorkspacePlan is derived from the agent manifest. Private project
// workspaces and public project checkouts have distinct identity files.
type WorkspacePlan struct {
	Root, Slug     string
	Agents         []string
	Private        map[string]bool
	ClosedAccounts map[string]any
	Custody        IdentityCustody
	Current        func(context.Context) error
}

func (p WorkspacePlan) paths() (map[string]string, error) {
	root, err := filepath.EvalSymlinks(p.Root)
	if err != nil || root != p.Root || !filepath.IsAbs(root) || !p.Custody.Valid() || p.Current == nil ||
		!identity.IsValidUsername(p.Slug) || len(p.Agents) == 0 || len(p.Agents) > 16384 {
		return nil, errIdentity
	}
	dirs := map[string]string{}
	for _, id := range p.Agents {
		parsed := identity.ParseAgentID(id)
		if parsed.Username != p.Slug || parsed.Kind == identity.AgentKindUnknown || dirs[id] != "" {
			return nil, errIdentity
		}
		dir := filepath.Join(root, "customers", p.Slug)
		if parsed.Kind == identity.AgentKindProject {
			if p.Private[id] {
				dir = filepath.Join(dir, ".system", "project-coaches", parsed.Project)
			} else {
				dir = filepath.Join(dir, "projects", parsed.Project)
			}
		}
		dirs[id] = dir
	}
	return dirs, nil
}

func (p WorkspacePlan) open(path string) (*os.Root, error) {
	if err := runtimerestore.AssertUserStorePath(p.Root, path); err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	if err := p.directoryCurrent(path, dir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}
func (p WorkspacePlan) directoryCurrent(path string, dir *os.Root) error {
	if err := runtimerestore.AssertUserStorePath(p.Root, path); err != nil {
		return err
	}
	before, err := dir.Stat(".")
	if err != nil {
		return err
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		return errIdentity
	}
	return nil
}

func readIdentity(dir *os.Root) ([]byte, error) {
	f, err := dir.OpenFile(identityFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > identityByteLimit || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errIdentity
	}
	raw, err := io.ReadAll(io.LimitReader(f, info.Size()+1))
	if err != nil {
		return nil, err
	}
	after, err := dir.Lstat(identityFile)
	if err != nil || !os.SameFile(info, after) || info.Size() != int64(len(raw)) || after.Size() != info.Size() ||
		!info.ModTime().Equal(after.ModTime()) || after.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, errIdentity
	}
	return raw, nil
}

func (p WorkspacePlan) Capture(ctx context.Context) (WorkspaceIdentities, error) {
	dirs, err := p.paths()
	if err != nil {
		return WorkspaceIdentities{}, err
	}
	if err := p.Current(ctx); err != nil {
		return WorkspaceIdentities{}, err
	}
	out := WorkspaceIdentities{IdentityCustody: p.Custody}
	if p.Custody.Epoch != nil {
		v := *p.Custody.Epoch
		out.Epoch = &v
	}
	total := 0
	for _, id := range p.Agents {
		if err := ctx.Err(); err != nil {
			return WorkspaceIdentities{}, err
		}
		file := capturedFile{AgentID: id}
		dir, err := p.open(dirs[id])
		if err == nil {
			raw, readErr := readIdentity(dir)
			currentErr := p.directoryCurrent(dirs[id], dir)
			if err := errors.Join(readErr, currentErr, dir.Close()); err != nil {
				return WorkspaceIdentities{}, err
			}
			if raw != nil {
				hash := sha256.Sum256(raw)
				content, sum := base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(hash[:])
				file.Content, file.SHA256 = &content, &sum
			}
		} else if p.Custody.Epoch != nil || !errors.Is(err, os.ErrNotExist) {
			return WorkspaceIdentities{}, err
		}
		encoded, err := json.Marshal(file)
		total += len(encoded) + 1
		if err != nil || total > maxActivationBytes {
			return WorkspaceIdentities{}, errIdentity
		}
		out.Files = append(out.Files, file)
	}
	if err := p.Current(ctx); err != nil {
		return WorkspaceIdentities{}, err
	}
	return out, nil
}

// Restore checks all digests before writing and rechecks both broker custody
// and the pinned directory immediately before each atomic replacement.
func (p WorkspacePlan) Restore(ctx context.Context, snapshot WorkspaceIdentities) error {
	restored, err := p.validatedFiles(snapshot)
	if err != nil {
		return err
	}
	dirs, err := p.paths()
	if err != nil {
		return err
	}
	if err := p.Current(ctx); err != nil {
		return err
	}
	for _, id := range p.Agents {
		if err := p.restoreOne(ctx, dirs[id], restored[id]); err != nil {
			return err
		}
	}
	return p.Current(ctx)
}
func (p WorkspacePlan) restoreOne(ctx context.Context, path string, want []byte) error {
	dir, err := p.open(path)
	if err != nil {
		if p.Custody.Epoch == nil && want == nil && errors.Is(err, os.ErrNotExist) {
			return p.Current(ctx)
		}
		return err
	}
	defer dir.Close()
	old, err := readIdentity(dir)
	if err != nil {
		return err
	}
	if (old == nil) == (want == nil) && bytes.Equal(old, want) {
		return nil
	}
	var temp string
	if want != nil {
		id, err := newUUIDv4()
		if err != nil {
			return err
		}
		temp = identityFile + "." + id + ".tmp"
		f, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer dir.Remove(temp)
		_, writeErr := f.Write(want)
		if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	if err := p.Current(ctx); err != nil {
		return err
	}
	if err := p.directoryCurrent(path, dir); err != nil {
		return err
	}
	if want == nil {
		err = dir.Remove(identityFile)
	} else {
		err = dir.Rename(temp, identityFile)
	}
	if err != nil {
		return err
	}
	fd, err := dir.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(fd.Sync(), fd.Close())
}

func (p WorkspacePlan) validatedFiles(snapshot WorkspaceIdentities) (map[string][]byte, error) {
	dirs, err := p.paths()
	if err != nil {
		return nil, err
	}
	if !p.Custody.Equal(snapshot.IdentityCustody) || len(dirs) != len(snapshot.Files) {
		return nil, errIdentity
	}
	restored := map[string][]byte{}
	for _, file := range snapshot.Files {
		_, seen := restored[file.AgentID]
		if seen || dirs[file.AgentID] == "" {
			return nil, errIdentity
		}
		raw, err := file.bytes()
		if err != nil {
			return nil, err
		}
		restored[file.AgentID] = raw
	}

	return restored, nil
}
