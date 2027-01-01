package classpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitecli"
)

const (
	policyErrorPrefix               = "apply-gateway-class-policy"
	installedPluginIndexStateKey    = "plugins.installedIndex"
	retiredMattermostFileSpecPrefix = "@openclaw/mattermost@file:"
	bundledCodexNpmPackage          = "@openclaw/codex"
	fleetBrokerURLTemplate          = "${FLEET_BROKER_URL}"
	apiSATokenPathTemplate          = "${OCTOGEE_API_SA_TOKEN_PATH}"
	connectorToolsPlugin            = "octogee-connector-tools"
	projectToolsPlugin              = "octogee-project-tools"
	boardToolsPlugin                = "octogee-board-tools"
	opsToolsPlugin                  = "octogee-ops-tools"
	accessToolsPlugin               = "octogee-access-tools"
)

var platformCapabilityPlugins = []string{
	connectorToolsPlugin,
	projectToolsPlugin,
	boardToolsPlugin,
	opsToolsPlugin,
	accessToolsPlugin,
	"octogee-broker-tools",
}

type Options struct {
	ConfigPath string
	LookupEnv  func(string) string
}

type Result struct {
	Applied      bool
	Reason       string
	Path         string
	GatewayClass string
}

func objectValue(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	return m
}

func ensureObject(parent map[string]any, key string) map[string]any {
	if existing := objectValue(parent[key]); existing != nil {
		return existing
	}
	created := map[string]any{}
	parent[key] = created
	return created
}

func toAnySlice(items []string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func addUnique(list []any, item string) []any {
	for _, existing := range list {
		if s, ok := existing.(string); ok && s == item {
			return list
		}
	}
	return append(list, item)
}

func addTools(rawList any, tools []string) []any {
	var out []any
	if list, ok := rawList.([]any); ok {
		out = append(out, list...)
	}
	for _, tool := range tools {
		out = addUnique(out, tool)
	}
	return out
}

func removeTools(rawList any, tools []string) []any {
	list, ok := rawList.([]any)
	if !ok {
		return []any{}
	}
	removed := make(map[string]bool, len(tools))
	for _, t := range tools {
		removed[t] = true
	}
	out := make([]any, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok && removed[s] {
			continue
		}
		out = append(out, item)
	}
	return out
}

func dedupeAnySlice(items []any) []any {
	seenStr := map[string]bool{}
	out := make([]any, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			if seenStr[s] {
				continue
			}
			seenStr[s] = true
		}
		out = append(out, item)
	}
	return out
}

func marshalJSONBytes(v any, indent bool, trailingNewline bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	if !trailingNewline {
		raw = bytes.TrimSuffix(raw, []byte("\n"))
	}
	return raw, nil
}

func isSecretRef(v any) bool {
	ref := objectValue(v)
	if ref == nil {
		return false
	}
	src, _ := ref["source"].(string)
	return src == "env" || src == "file" || src == "exec"
}

func projectAgentStoreSecretRef(config map[string]any) {
	db := objectValue(config["database"])
	if db == nil {
		return
	}
	pg := objectValue(db["postgres"])
	if pg == nil {
		return
	}
	pg["connection"] = map[string]any{
		"source":   "env",
		"provider": "default",
		"id":       "OPENCLAW_AGENT_STORE_DSN",
	}
}

func enablePlatformPlugin(config map[string]any, id string, isolated bool) {
	plugins := ensureObject(config, "plugins")
	entries := ensureObject(plugins, "entries")
	if allow, ok := plugins["allow"].([]any); ok {
		plugins["allow"] = addUnique(allow, id)
	} else if !isolated {
		plugins["allow"] = []any{id}
	}
	entry := ensureObject(entries, id)
	ensureObject(entry, "config")
	if isolated {
		if _, exists := entry["enabled"]; !exists || entry["enabled"] == nil {
			entry["enabled"] = true
		}
	} else {
		entry["enabled"] = true
	}
}

func addIsolatedToolCapabilities(config map[string]any, capabilities []string) {
	tools := ensureObject(config, "tools")
	alsoAllow, _ := tools["alsoAllow"].([]any)
	if allow, ok := tools["allow"].([]any); ok && len(allow) > 0 {
		combined := make([]any, 0, len(allow)+len(alsoAllow)+len(capabilities))
		combined = append(combined, allow...)
		combined = append(combined, alsoAllow...)
		for _, capName := range capabilities {
			combined = append(combined, capName)
		}
		tools["allow"] = dedupeAnySlice(combined)
		delete(tools, "alsoAllow")
	} else {
		combined := make([]any, 0, len(alsoAllow)+len(capabilities))
		combined = append(combined, alsoAllow...)
		for _, capName := range capabilities {
			combined = append(combined, capName)
		}
		tools["alsoAllow"] = dedupeAnySlice(combined)
	}
}

func removeIsolatedToolCapabilities(config map[string]any, capabilities []string) {
	tools := objectValue(config["tools"])
	if tools == nil {
		return
	}
	if _, ok := tools["allow"].([]any); ok {
		tools["allow"] = removeTools(tools["allow"], capabilities)
	}
	if _, ok := tools["alsoAllow"].([]any); ok {
		nextAlso := removeTools(tools["alsoAllow"], capabilities)
		if len(nextAlso) > 0 {
			tools["alsoAllow"] = nextAlso
		} else {
			delete(tools, "alsoAllow")
		}
	}
}

func convergePlatformCapabilities(config map[string]any, isolated bool) {
	meta := ensureObject(config, "meta")
	migrations := ensureObject(meta, "migrations")
	migrations["skillWorkshopPlugin"] = true
	tools := ensureObject(config, "tools")
	if isolated {
		caps := append(workflowToolsList(), "memory_search", "memory_get")
		addIsolatedToolCapabilities(config, caps)
	} else {
		delete(tools, "profile")
		tools["allow"] = toAnySlice(sharedCoachAllowedToolsList())
		delete(tools, "alsoAllow")
	}
	for _, id := range platformCapabilityPlugins {
		enablePlatformPlugin(config, id, isolated)
	}
}

func safeJSONInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || math.Abs(n) > 9007199254740991 {
			return 0, false
		}
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func removeMatchingNpmInstallRecord(
	ctx context.Context,
	openclawDir string,
	pluginID string,
	lookup func(string) string,
	matchesSpec func(string) bool,
) (bool, error) {
	dbPath := filepath.Join(openclawDir, "state", "openclaw.sqlite")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	qOpts := sqlitecli.Options{ReadOnly: true, LookupEnv: lookup}
	exists, err := sqlitecli.TableExists(ctx, dbPath, "config_machine_state", qOpts)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	type stateRow struct {
		ValueJSON *string `json:"value_json"`
	}
	rows, err := sqlitecli.QueryJSON[stateRow](
		ctx,
		dbPath,
		"SELECT value_json FROM config_machine_state WHERE state_key = "+sqlitecli.TextLiteral(installedPluginIndexStateKey),
		qOpts,
	)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 || rows[0].ValueJSON == nil {
		return false, nil
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(*rows[0].ValueJSON), &value); err != nil || value == nil {
		return false, nil
	}
	index := objectValue(value["index"])
	installRecords := objectValue(index["installRecords"])
	record := objectValue(installRecords[pluginID])
	if record == nil || record["source"] != "npm" {
		return false, nil
	}
	spec, ok := record["spec"].(string)
	if !ok || !matchesSpec(spec) {
		return false, nil
	}
	delete(installRecords, pluginID)
	nextRev := int64(1)
	if prev, ok := safeJSONInt64(value["revision"]); ok {
		nextRev = prev + 1
	}
	revision := max(time.Now().UnixMilli(), nextRev)
	value["revision"] = revision
	encoded, err := marshalJSONBytes(value, false, false)
	if err != nil {
		return false, err
	}
	stmt := fmt.Sprintf(
		"UPDATE config_machine_state SET value_json = %s, updated_at_ms = %d WHERE state_key = %s",
		sqlitecli.TextLiteral(string(encoded)),
		revision,
		sqlitecli.TextLiteral(installedPluginIndexStateKey),
	)
	if err := sqlitecli.Exec(ctx, dbPath, stmt, sqlitecli.Options{LookupEnv: lookup}); err != nil {
		return false, err
	}
	return true, nil
}

func resolveOpenClawJSONPath(lookup func(string) string) string {
	if cfg := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH")); cfg != "" {
		return cfg
	}
	dir := lookup("OPENCLAW_DIR")
	if dir == "" {
		home := lookup("HOME")
		if home == "" {
			home = "/home/node"
		}
		dir = filepath.Join(home, ".openclaw")
	}
	return filepath.Join(dir, "openclaw.json")
}

func resolveGatewayClass(lookup func(string) string) string {
	if identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		return "isolated"
	}
	return "shared"
}

func Apply(ctx context.Context, opts Options) (Result, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = resolveOpenClawJSONPath(lookup)
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Result{Applied: false, Reason: "no-openclaw-json"}, nil
		}
		return Result{}, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Result{}, fmt.Errorf(
			"%s: %s is not valid JSON — refusing to overwrite (%v)",
			policyErrorPrefix, configPath, err,
		)
	}
	config := objectValue(parsed)
	if config == nil {
		return Result{}, fmt.Errorf(
			"%s: %s is not valid JSON — refusing to overwrite (root must be an object)",
			policyErrorPrefix, configPath,
		)
	}

	gatewayClass := resolveGatewayClass(lookup)
	openclawDir := lookup("OPENCLAW_DIR")
	if openclawDir == "" {
		openclawDir = filepath.Dir(configPath)
	}

	retiredMMRemoved, err := removeMatchingNpmInstallRecord(ctx, openclawDir, "mattermost", lookup, func(spec string) bool {
		return strings.HasPrefix(spec, retiredMattermostFileSpecPrefix)
	})
	if err != nil {
		return Result{}, err
	}
	staleCodexRemoved, err := removeMatchingNpmInstallRecord(ctx, openclawDir, "codex", lookup, func(spec string) bool {
		return spec == bundledCodexNpmPackage || strings.HasPrefix(spec, bundledCodexNpmPackage+"@")
	})
	if err != nil {
		return Result{}, err
	}

	beforeBytes, err := marshalJSONBytes(config, false, false)
	if err != nil {
		return Result{}, err
	}

	if gatewayClass == "shared" {
		if err := applyFullSharedPolicy(ctx, configPath, config, openclawDir, lookup); err != nil {
			return Result{}, err
		}
	} else {
		if err := applyIsolatedPolicy(config, openclawDir, lookup); err != nil {
			return Result{}, err
		}
	}

	afterBytes, err := marshalJSONBytes(config, false, false)
	if err != nil {
		return Result{}, err
	}
	if bytes.Equal(beforeBytes, afterBytes) {
		installRemoved := retiredMMRemoved || staleCodexRemoved
		reason := "already-set"
		if retiredMMRemoved {
			reason = "retired-mattermost-install"
		} else if staleCodexRemoved {
			reason = "source-mismatched-codex-install"
		}
		res := Result{
			Applied:      installRemoved,
			Reason:       reason,
			GatewayClass: gatewayClass,
		}
		if installRemoved {
			res.Path = configPath
		}
		return res, nil
	}

	outBytes, err := marshalJSONBytes(config, true, false)
	if err != nil {
		return Result{}, err
	}
	if err := atomicfile.WriteFileStrictAtomically(configPath, outBytes, 0o600); err != nil {
		return Result{}, err
	}
	return Result{
		Applied:      true,
		Path:         configPath,
		GatewayClass: gatewayClass,
	}, nil
}

func RunWithIO(ctx context.Context, args []string, lookup func(string) string, stdout, stderr io.Writer) int {
	var cfgPath string
	if len(args) > 0 {
		cfgPath = strings.TrimSpace(args[0])
	}
	res, err := Apply(ctx, Options{
		ConfigPath: cfgPath,
		LookupEnv:  lookup,
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if res.Applied {
		_, _ = fmt.Fprintf(stdout, "[apply-gateway-class-policy] applied class=%s in %s\n", res.GatewayClass, res.Path)
	} else {
		_, _ = fmt.Fprintf(stdout, "[apply-gateway-class-policy] skipped: %s\n", res.Reason)
	}
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), args, os.Getenv, os.Stdout, os.Stderr)
}
