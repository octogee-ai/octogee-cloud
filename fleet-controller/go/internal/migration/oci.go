package migration

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

type ReadArtifact func(context.Context, string, string, int64) ([]byte, error)
type descriptor struct {
	Digest string
	Size   int64
	Diff   string `json:"-"`
}
type runtimeImage struct {
	layers []descriptor
	launch map[string]any
}

var imageHash = regexp.MustCompile("^sha256:[a-f0-9]{64}$")

const descriptorLimit = 512 << 10

func checkContent(raw []byte, digest string, size int64) error {
	if !imageHash.MatchString(digest) || int64(len(raw)) != size || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != digest {
		return errors.New("OCI content identity mismatch")
	}
	return nil
}
func readRuntimeImage(ctx context.Context, read ReadArtifact, digest string) (runtimeImage, error) {
	var out runtimeImage
	if !imageHash.MatchString(digest) {
		return out, errors.New("invalid runtime image digest")
	}
	data, err := read(ctx, "manifests", digest, descriptorLimit)
	if err != nil {
		return out, err
	}
	if err = checkContent(data, digest, int64(len(data))); err != nil {
		return out, err
	}
	var manifest struct {
		SchemaVersion int
		Manifests     []any
		Config        descriptor
		Layers        []descriptor
	}
	if len(data) > descriptorLimit || json.Unmarshal(data, &manifest) != nil || manifest.SchemaVersion != 2 {
		return out, errors.New("invalid OCI manifest")
	}
	if manifest.Manifests != nil {
		return out, ErrRuntimeBudget
	}
	cfg := manifest.Config
	if !imageHash.MatchString(cfg.Digest) || cfg.Size < 1 || cfg.Size > descriptorLimit || len(manifest.Layers) == 0 {
		return out, errors.New("invalid OCI config descriptor")
	}
	data, err = read(ctx, "blobs", cfg.Digest, cfg.Size)
	if err != nil {
		return out, err
	}
	if err = checkContent(data, cfg.Digest, cfg.Size); err != nil {
		return out, err
	}
	var image struct {
		OS, Architecture, Variant string
		Config                    map[string]any
		RootFS                    struct {
			Type    string
			DiffIDs []string `json:"diff_ids"`
		}
	}
	if json.Unmarshal(data, &image) != nil || image.OS == "" || image.Architecture == "" || image.RootFS.Type != "layers" || len(image.RootFS.DiffIDs) != len(manifest.Layers) {
		return out, errors.New("invalid OCI root filesystem")
	}
	out.launch = map[string]any{"platform": []string{image.OS, image.Architecture, image.Variant}}
	for _, k := range []string{"Entrypoint", "Cmd", "User", "WorkingDir", "Shell", "Volumes"} {
		if v, ok := image.Config[k]; ok {
			out.launch[k] = v
		}
	}
	env, ok := image.Config["Env"].([]any)
	if !ok {
		return out, errors.New("missing OCI environment")
	}
	var filtered []string
	seen := map[string]bool{}
	for _, item := range env {
		text, ok := item.(string)
		key, _, _ := strings.Cut(text, "=")
		if !ok || key == "" || seen[key] {
			return out, errors.New("invalid OCI environment")
		}
		seen[key] = true
		if !strings.HasPrefix(text, "BUILD_SHA=") {
			filtered = append(filtered, text)
		}
	}
	slices.Sort(filtered)
	out.launch["environment"] = filtered
	out.layers = manifest.Layers
	for i, diff := range image.RootFS.DiffIDs {
		d := &out.layers[i]
		if !imageHash.MatchString(diff) || !imageHash.MatchString(d.Digest) || d.Size < 1 {
			return runtimeImage{}, errors.New("invalid OCI layer")
		}
		d.Diff = diff
	}
	return out, nil
}

var runtimeRoots = []string{"usr/local/lib/node_modules/openclaw", "opt/openclaw-aot", "usr/local/bin/node", "usr/local/bin/openclaw", "usr/local/bin/entrypoint.sh", "octogee/gateway/bundled-entrypoint-runner.sh", "opt/openclaw-runtime-deps", "octogee/extensions", "usr/lib", "lib", "lib64", "etc/ld.so.conf", "etc/ld.so.conf.d", "etc/ld.so.cache", "etc/ld.so.preload"}

func runtimePath(name string) (inside, ancestor bool) {
	for _, root := range runtimeRoots {
		if name == root || strings.HasPrefix(name, root+"/") {
			inside = true
		}
		if name == "." || strings.HasPrefix(root, name+"/") {
			ancestor = true
		}
	}
	return
}
func runtimeEntry(h *tar.Header) (string, error) {
	if h.Name == "" || strings.Contains(h.Name, "\\") || path.IsAbs(h.Name) || slices.Contains(strings.Split(h.Name, "/"), "..") {
		return "", errors.New("invalid OCI entry path")
	}
	name := path.Clean(h.Name)
	parts := strings.Split(name, "/")
	for i, p := range parts {
		if !strings.HasPrefix(p, ".wh.") {
			continue
		}
		subject := path.Clean(strings.Join(parts[:i], "/"))
		if p != ".wh..wh..opq" {
			subject = path.Join(subject, p[4:])
		}
		if inside, ancestor := runtimePath(subject); inside || ancestor {
			return "", ErrRuntimeBudget
		}
		return "", nil
	}
	inside, ancestor := runtimePath(name)
	if !inside && !ancestor {
		return "", nil
	}
	if h.Typeflag != tar.TypeDir && (ancestor || h.Typeflag != tar.TypeReg) {
		return "", ErrRuntimeBudget
	}
	for k := range h.PAXRecords {
		switch k {
		case "path", "size", "mtime", "atime", "ctime":
		default:
			return "", ErrRuntimeBudget
		}
	}
	return name, nil
}

type fileProof struct {
	Kind     byte
	Mode     int64
	UID, GID int
	Digest   string
}

func scanRuntimeLayer(ctx context.Context, read ReadArtifact, d descriptor, files map[string]fileProof, remaining *int64) error {
	data, err := read(ctx, "blobs", d.Digest, d.Size)
	if err != nil {
		return err
	}
	if err = checkContent(data, d.Digest, d.Size); err != nil {
		return err
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	sum := sha256.New()
	max := min(*remaining, int64(192<<20))
	limited := &io.LimitedReader{R: io.TeeReader(gz, sum), N: max + 1}
	tr := tar.NewReader(limited)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if limited.N == 0 {
			return ErrRuntimeBudget
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, err := runtimeEntry(h)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		fp := sha256.New()
		_, err = io.Copy(fp, tr)
		if limited.N == 0 {
			return ErrRuntimeBudget
		}
		if err != nil {
			return err
		}
		files[name] = fileProof{h.Typeflag, h.Mode, h.Uid, h.Gid, fmt.Sprintf("%x", fp.Sum(nil))}
		if len(files) > 30000 {
			return ErrRuntimeBudget
		}
	}
	var buf [4096]byte
	for {
		n, err := limited.Read(buf[:])
		if limited.N == 0 {
			return ErrRuntimeBudget
		}
		for _, b := range buf[:n] {
			if b != 0 {
				return errors.New("unexpected trailing OCI archive content")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if fmt.Sprintf("sha256:%x", sum.Sum(nil)) != d.Diff {
		return errors.New("OCI filesystem digest mismatch")
	}
	*remaining -= max + 1 - limited.N
	return nil
}

var ErrRuntimeDifferent = errors.New("verified OpenClaw runtimes differ")

func CompareRuntime(ctx context.Context, readSource, readTarget ReadArtifact, source, target string) error {
	left, err := readRuntimeImage(ctx, readSource, source)
	if err != nil {
		return err
	}
	right, err := readRuntimeImage(ctx, readTarget, target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(left.launch, right.launch) {
		return fmt.Errorf("OCI launch configuration differs: %w", ErrRuntimeDifferent)
	}
	i := 0
	for i < len(left.layers) && i < len(right.layers) && left.layers[i] == right.layers[i] {
		i++
	}
	if i == 0 {
		return ErrRuntimeBudget
	}
	var sizes []int64
	tails := [][]descriptor{left.layers[i:], right.layers[i:]}
	for _, tail := range tails {
		for _, d := range tail {
			sizes = append(sizes, d.Size)
		}
	}
	if err := CheckComparisonLayers(sizes); err != nil {
		return err
	}
	remaining := int64(512 << 20)
	files := [2]map[string]fileProof{{}, {}}
	readers := [2]ReadArtifact{readSource, readTarget}
	for n, tail := range tails {
		for _, d := range tail {
			if err := scanRuntimeLayer(ctx, readers[n], d, files[n], &remaining); err != nil {
				return err
			}
		}
	}
	if !reflect.DeepEqual(files[0], files[1]) {
		return fmt.Errorf("installed OpenClaw runtime files differ: %w", ErrRuntimeDifferent)
	}
	return nil
}
