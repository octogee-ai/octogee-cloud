package heldnativeoffline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"time"
)

var replacePathRe = regexp.MustCompile(`(?i)^[a-z0-9_-]+(?:\.[a-z0-9_-]+)*$`)

func HasIndirectOrExecutableInput(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if HasIndirectOrExecutableInput(item) {
				return true
			}
		}
		return false
	case map[string]any:
		if v["source"] == "exec" {
			return true
		}
		if _, hasInc := v["$include"]; hasInc {
			return true
		}
		for _, child := range v {
			if HasIndirectOrExecutableInput(child) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func AssertSupportedConfig(value any) error {
	if HasIndirectOrExecutableInput(value) {
		return errors.New("Held Native offline config requires indirect, executable or externally installed state")
	}
	root, _ := value.(map[string]any)
	plugins, _ := root["plugins"].(map[string]any)
	if plugins != nil {
		if load, ok := plugins["load"].(map[string]any); ok {
			if paths, exists := load["paths"]; exists && paths != nil {
				arr, ok := paths.([]any)
				if !ok || len(arr) > 0 {
					return errors.New("Held Native offline config requires indirect, executable or externally installed state")
				}
			}
		}
		if installs, exists := plugins["installs"]; exists && installs != nil {
			m, ok := installs.(map[string]any)
			if !ok || len(m) > 0 {
				return errors.New("Held Native offline config requires indirect, executable or externally installed state")
			}
		}
	}
	return nil
}

func MergePatchValueAlreadyApplied(current any, patch any) bool {
	if patchArr, ok := patch.([]any); ok {
		curArr, ok := current.([]any)
		if !ok || len(curArr) != len(patchArr) {
			return false
		}
		for i, v := range patchArr {
			if !MergePatchValueAlreadyApplied(curArr[i], v) {
				return false
			}
		}
		return true
	}
	patchObj, ok := patch.(map[string]any)
	if !ok {
		return reflect.DeepEqual(current, patch)
	}
	curObj, ok := current.(map[string]any)
	if !ok || curObj == nil {
		return false
	}
	for k, v := range patchObj {
		curVal, present := curObj[k]
		if v == nil {
			if present {
				return false
			}
			continue
		}
		if !present || !MergePatchValueAlreadyApplied(curVal, v) {
			return false
		}
	}
	return true
}

func readProjectionValue(value any, names []string) (any, bool) {
	cur := value
	for _, key := range names {
		obj, ok := cur.(map[string]any)
		if !ok || obj == nil {
			return nil, false
		}
		child, exists := obj[key]
		if !exists {
			return nil, false
		}
		cur = child
	}
	return cur, true
}

func replacementPaths(proj ProjectionPlan) ([]string, error) {
	var out []string
	for _, p := range proj.ReplacePaths {
		if !replacePathRe.MatchString(p) {
			return nil, errors.New("Held Native offline config does not have concrete replace paths")
		}
		if v, ok := readProjectionValue(proj.Patch, strings.Split(p, ".")); ok && v != nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func serializedProjection(proj ProjectionPlan) (ProjectionPlan, error) {
	raw, err := json.Marshal(proj.Patch)
	if err != nil {
		return ProjectionPlan{}, err
	}
	var copied map[string]any
	if err := json.Unmarshal(raw, &copied); err != nil {
		return ProjectionPlan{}, err
	}
	return ProjectionPlan{Patch: copied, ReplacePaths: proj.ReplacePaths}, nil
}

func projected(value any, proj ProjectionPlan, paths []string) bool {
	if !MergePatchValueAlreadyApplied(value, proj.Patch) {
		return false
	}
	for _, p := range paths {
		names := strings.Split(p, ".")
		v1, ok1 := readProjectionValue(value, names)
		v2, ok2 := readProjectionValue(proj.Patch, names)
		if ok1 != ok2 || !reflect.DeepEqual(v1, v2) {
			return false
		}
	}
	return true
}

func assertCompleteNativeDryRun(stdout string) error {
	var proof struct {
		OK     bool `json:"ok"`
		Checks struct {
			Schema                bool `json:"schema"`
			Resolvability         bool `json:"resolvability"`
			ResolvabilityComplete bool `json:"resolvabilityComplete"`
		} `json:"checks"`
		SkippedExecRefs *int `json:"skippedExecRefs"`
	}
	if err := json.Unmarshal([]byte(stdout), &proof); err != nil {
		return errors.New("Held Native staged config validation emitted no structured proof")
	}
	if !proof.OK || !proof.Checks.Schema || !proof.Checks.Resolvability ||
		!proof.Checks.ResolvabilityComplete || proof.SkippedExecRefs == nil || *proof.SkippedExecRefs != 0 {
		return errors.New("Held Native staged config did not verify all secret references")
	}
	return nil
}

type StageReadResult struct {
	Value         any
	ContentSha256 string
}

type StagedNativeConfig interface {
	Environment() map[string]string
	Read() (StageReadResult, error)
	AssertPrivateStaging(ctx context.Context) error
	AssertOwnerAnchorsAndRoster(value any) error
}

type OpenClawCommandResult struct {
	Code   int
	Stdout string
}

type OpenClawRunner func(ctx context.Context, args []string, env map[string]string, stdin string) (OpenClawCommandResult, error)

func defaultRunOpenClaw(ctx context.Context, args []string, env map[string]string, stdin string) (OpenClawCommandResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "/usr/local/bin/openclaw", args...)
	envSlice := make([]string, 0, len(env))
	for k, v := range env {
		envSlice = append(envSlice, k+"="+v)
	}
	cmd.Env = envSlice
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if err == nil {
		return OpenClawCommandResult{Code: 0, Stdout: stdout.String()}, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return OpenClawCommandResult{Code: exitErr.ExitCode(), Stdout: stdout.String()}, nil
	}
	return OpenClawCommandResult{Code: 1, Stdout: stdout.String()}, err
}

func ApplyHeldNativeStagedConfig(
	ctx context.Context,
	stage StagedNativeConfig,
	compose ProjectionComposer,
	assertHeld func(context.Context) error,
	runNative OpenClawRunner,
) (beforeSha string, stagedSha string, changed bool, err error) {
	if runNative == nil {
		runNative = defaultRunOpenClaw
	}
	check := func() error {
		if err := assertHeld(ctx); err != nil {
			return err
		}
		return stage.AssertPrivateStaging(ctx)
	}
	native := func(args []string, stdin string) (string, error) {
		if err := check(); err != nil {
			return "", err
		}
		res, runErr := runNative(ctx, args, stage.Environment(), stdin)
		if err := check(); err != nil {
			return "", err
		}
		if runErr != nil || res.Code != 0 {
			cmdName := ""
			if len(args) > 1 {
				cmdName = args[1]
			}
			return "", fmt.Errorf("Held Native staged config command refused (%s)", cmdName)
		}
		return res.Stdout, nil
	}

	if err := check(); err != nil {
		return "", "", false, err
	}
	before, err := stage.Read()
	if err != nil {
		return "", "", false, err
	}
	if !sha256HexRe.MatchString(before.ContentSha256) {
		return "", "", false, errors.New("Held Native staged config lacks an observed file digest")
	}
	if err := stage.AssertOwnerAnchorsAndRoster(before.Value); err != nil {
		return "", "", false, err
	}
	composed, err := compose(before.Value)
	if err != nil {
		return "", "", false, err
	}
	plan, err := serializedProjection(composed)
	if err != nil {
		return "", "", false, err
	}
	paths, err := replacementPaths(plan)
	if err != nil {
		return "", "", false, err
	}
	patchArgs := []string{"config", "patch", "--stdin"}
	for _, p := range paths {
		patchArgs = append(patchArgs, "--replace-path", p)
	}
	patchBytes, err := json.Marshal(plan.Patch)
	if err != nil {
		return "", "", false, err
	}
	patchStr := string(patchBytes)

	dryArgs := append(append([]string{}, patchArgs...), "--dry-run", "--json")
	dryOut, err := native(dryArgs, patchStr)
	if err != nil {
		return "", "", false, err
	}
	if err := assertCompleteNativeDryRun(dryOut); err != nil {
		return "", "", false, err
	}

	unchanged := projected(before.Value, plan, paths)
	if !unchanged {
		if _, err := native(patchArgs, patchStr); err != nil {
			return "", "", false, err
		}
	}
	if _, err := native([]string{"config", "validate", "--json"}, ""); err != nil {
		return "", "", false, err
	}

	after, err := stage.Read()
	if err != nil {
		return "", "", false, err
	}
	afterComposed, err := compose(after.Value)
	if err != nil {
		return "", "", false, err
	}
	afterPlan, err := serializedProjection(afterComposed)
	if err != nil {
		return "", "", false, err
	}
	afterPaths, err := replacementPaths(afterPlan)
	if err != nil {
		return "", "", false, err
	}
	if !sha256HexRe.MatchString(after.ContentSha256) ||
		(before.ContentSha256 == after.ContentSha256) != unchanged ||
		!projected(after.Value, plan, paths) ||
		!projected(after.Value, afterPlan, afterPaths) {
		return "", "", false, errors.New("Held Native staged file does not match the complete mounted config plan")
	}
	if err := stage.AssertOwnerAnchorsAndRoster(after.Value); err != nil {
		return "", "", false, err
	}
	if err := check(); err != nil {
		return "", "", false, err
	}
	return before.ContentSha256, after.ContentSha256, !unchanged, nil
}
