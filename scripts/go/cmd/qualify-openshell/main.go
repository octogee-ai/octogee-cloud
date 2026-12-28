// Command qualify-openshell measures whether an OpenShell deployment keeps two tenants apart and writes a receipt.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	qualification "github.com/octogee-ai/octogee-cloud/scripts/go/internal/openshellqualification"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	passed, err := run(ctx, os.Args[1:], os.Stdout, qualification.LiveProber)
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "openshell-qualification error: %v\n", err)
		os.Exit(2)
	case !passed:
		os.Exit(1)
	}
}

type options struct {
	mode, output, binary, policyFile, configFile, probeFile string
	qualification.Deployment
}

func parse(args []string) (options, error) {
	o := options{binary: "openshell", Deployment: qualification.Deployment{
		Target: qualification.SharedBarn, AgentA: qualification.DefaultAgentA, AgentB: qualification.DefaultAgentB,
		SandboxA: "octogee-test-sbx-a", SandboxB: "octogee-test-sbx-b", InternalHosts: []string{"host.openshell.internal"},
	}}
	var hosts string
	flags := map[string]*string{
		"--mode": &o.mode, "--target": &o.Target, "--output": &o.output, "--openshell-bin": &o.binary,
		"--agent-a": &o.AgentA, "--agent-b": &o.AgentB, "--sandbox-a": &o.SandboxA, "--sandbox-b": &o.SandboxB,
		"--workspace-a": &o.WorkspaceA, "--workspace-b": &o.WorkspaceB, "--internal-hosts": &hosts,
		"--dns-canary-zone": &o.CanaryZone, "--dns-canary-token": &o.CanaryToken, "--dns-canary-url": &o.CanaryURL,
		"--policy-file": &o.policyFile, "--config-file": &o.configFile, "--probe-file": &o.probeFile,
	}
	given := map[string]bool{}
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			continue
		}
		flag, value, inline := strings.Cut(args[i], "=")
		target, known := flags[flag]
		if !known {
			return o, fmt.Errorf("Unknown CLI argument \"%s\".", args[i])
		}
		if !inline {
			if i++; i == len(args) {
				return o, fmt.Errorf("Missing value for CLI flag %s", flag)
			}
			value = args[i]
		}
		*target, given[flag] = value, true
	}
	switch o.mode {
	case "offline":
		o.mode = qualification.ModeOffline
	case qualification.ModeOffline, qualification.ModeLive:
	default:
		if given["--mode"] {
			return o, fmt.Errorf("Invalid --mode \"%s\"; expected \"offline\", \"offline-selftest\", or \"live\".", o.mode)
		}
		return o, errors.New(`Missing required --mode flag; specify "--mode=offline" (synthetic self-test) or "--mode=live" (live octogee-test qualification).`)
	}
	if o.Target != qualification.Builder && o.Target != qualification.SharedBarn {
		return o, fmt.Errorf("Invalid --target \"%s\"; expected \"builder\" or \"shared-barn\".", o.Target)
	}
	if given["--internal-hosts"] {
		o.InternalHosts = nil
		for host := range strings.SplitSeq(hosts, ",") {
			if host = strings.TrimSpace(host); host != "" {
				o.InternalHosts = append(o.InternalHosts, host)
			}
		}
		if len(o.InternalHosts) == 0 {
			return o, errors.New("Invalid --internal-hosts: must specify at least one target host.")
		}
	}
	if o.CanaryURL != "" && o.CanaryZone == "" {
		return o, errors.New("Missing required --dns-canary-zone when --dns-canary-url is provided; refusing to fall back to an undelegated zone.")
	}
	if o.CanaryZone != "" && !qualification.ValidDNSZone(o.CanaryZone) {
		return o, fmt.Errorf("Invalid --dns-canary-zone \"%s\"; expected a valid DNS zone.", o.CanaryZone)
	}
	if o.CanaryToken != "" && !qualification.ValidDNSLabel(o.CanaryToken) {
		return o, fmt.Errorf("Invalid --dns-canary-token \"%s\"; expected a valid DNS label (a-z, 0-9, hyphen, 1-63 chars).", o.CanaryToken)
	}
	o.WorkspaceA = cmp.Or(o.WorkspaceA, qualification.WorkspaceName(o.AgentA))
	o.WorkspaceB = cmp.Or(o.WorkspaceB, qualification.WorkspaceName(o.AgentB))
	return o, nil
}

func run(ctx context.Context, args []string, stdout io.Writer, live func(binary string) qualification.Prober) (bool, error) {
	o, err := parse(args)
	if err != nil {
		return false, err
	}
	var bundle qualification.Bundle
	var sources []string
	if o.mode == qualification.ModeLive {
		if bundle, sources, err = o.outsideEvidence(); err != nil {
			return false, err
		}
		bundle = live(o.binary).Measure(ctx, o.Deployment, bundle)
		if err := ctx.Err(); err != nil {
			return false, err
		}
	} else {
		bundle = qualification.Synthetic(o.Deployment)
	}
	receipt := qualification.Evaluate(bundle, o.Target, o.mode, sources, time.Now())
	var document bytes.Buffer
	encoder := json.NewEncoder(&document)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(receipt); err != nil {
		return false, err
	}
	if o.output != "" {
		if err := os.MkdirAll(filepath.Dir(o.output), 0o755); err != nil {
			return false, err
		}
		if err := os.WriteFile(o.output, document.Bytes(), 0o644); err != nil {
			return false, err
		}
	}
	_, err = stdout.Write(document.Bytes())
	return receipt.Verdict == "PASS", err
}

func (o options) outsideEvidence() (qualification.Bundle, []string, error) {
	bundle := qualification.Unproven(o.Target)
	var sources []string
	for _, input := range []struct {
		path  string
		apply func([]byte) error
	}{
		{o.policyFile, bundle.ApplyPolicy},
		{o.configFile, bundle.ApplyConfig},
		{o.probeFile, func(document []byte) (err error) {
			sources, err = bundle.ApplyOperatorEvidence(document)
			return err
		}},
	} {
		if input.path == "" {
			continue
		}
		document, err := os.ReadFile(input.path)
		if err != nil {
			return bundle, nil, err
		}
		if err := input.apply(document); err != nil {
			return bundle, nil, err
		}
	}
	return bundle, slices.Compact(sources), nil
}
