package helm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	immutableTagDigestRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*@sha256:[a-f0-9]{64}$`)
	sha256Hex64Re        = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func ComputeChartFingerprint(chartPath string) (string, error) {
	files, err := walkSortedFiles(chartPath)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(chartPath, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func walkSortedFiles(root string) ([]string, error) {
	var out []string
	var walk func(relDir string) error
	walk = func(relDir string) error {
		abs := root
		if relDir != "" {
			abs = filepath.Join(root, filepath.FromSlash(relDir))
		}
		entries, err := os.ReadDir(abs)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, entry := range entries {
			relPath := entry.Name()
			if relDir != "" {
				relPath = relDir + "/" + entry.Name()
			}
			absPath := filepath.Join(root, filepath.FromSlash(relPath))
			info, err := os.Lstat(absPath)
			if err != nil {
				return err
			}
			if info.IsDir() {
				if err := walk(relPath); err != nil {
					return err
				}
			} else if info.Mode().IsRegular() {
				out = append(out, relPath)
			}
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	return out, nil
}

type SharedRuntimeInputs struct {
	GatewayClass                string
	ImageTag                    string
	GatewayEdgeImageTag         string
	ChartFingerprint            string
	DeploymentIntentFingerprint string
	ValuesFile                  string
}

func SharedRuntimeIntentForValues(opts SharedRuntimeInputs, values []byte, hasValues bool) string {
	if opts.GatewayClass != "shared" ||
		!immutableTagDigestRe.MatchString(opts.ImageTag) ||
		!immutableTagDigestRe.MatchString(opts.GatewayEdgeImageTag) ||
		!sha256Hex64Re.MatchString(opts.ChartFingerprint) ||
		!sha256Hex64Re.MatchString(opts.DeploymentIntentFingerprint) {
		return ""
	}
	if (opts.ValuesFile != "") != hasValues {
		return ""
	}
	header, _ := json.Marshal([]any{
		"v1",
		opts.DeploymentIntentFingerprint,
		opts.ChartFingerprint,
		opts.ImageTag,
		opts.GatewayEdgeImageTag,
		hasValues,
	})
	h := sha256.New()
	h.Write(header)
	h.Write([]byte{0})
	if len(values) > 0 {
		h.Write(values)
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil))
}

func CanonicalFingerprint(v any) string {
	raw := canonicalJSON(v)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func canonicalJSON(v any) string {
	if v == nil {
		return "null"
	}
	switch val := v.(type) {
	case bool:
		if val {
			return "true"
		}
		return "false"
	case string:
		b, _ := json.Marshal(val)
		return string(b)
	case float64, int, int64:
		b, _ := json.Marshal(val)
		return string(b)
	case []any:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = canonicalJSON(item)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case []string:
		parts := make([]string, len(val))
		for i, item := range val {
			parts[i] = canonicalJSON(item)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k, item := range val {
			if item == nil {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			kb, _ := json.Marshal(k)
			parts = append(parts, string(kb)+":"+canonicalJSON(val[k]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "null"
		}
		var normalized any
		if err := json.Unmarshal(b, &normalized); err != nil {
			return string(b)
		}
		return canonicalJSON(normalized)
	}
}
