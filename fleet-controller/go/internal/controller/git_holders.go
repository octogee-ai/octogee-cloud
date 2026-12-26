package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/provisioningsync"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

const gitHolderGrace = 10 * time.Minute

type gitHolderService interface {
	GitHolders(context.Context) (provisioningsync.GitHolderSnapshot, error)
	ReleaseAbsentHolder(context.Context, string, time.Time) error
}

type gitHolderSweep struct {
	host    func() (*hosts.GiteaGitHost, error)
	cursor  hosts.GatewaySweep
	service gitHolderService
	live    func(context.Context) (map[string]bool, error)
	mode    string
	now     func() time.Time
	log     func(string)
	absent  map[string]time.Time
}

func (s *gitHolderSweep) tick(ctx context.Context) error {
	if s.mode != "dry-run" && s.mode != "enforce" {
		return errors.New("unknown gateway Git housekeeping mode")
	}
	snapshotAt := s.now()
	var rows provisioningsync.GitHolderSnapshot
	if s.service != nil {
		var err error
		if rows, err = s.service.GitHolders(ctx); err != nil {
			return err
		}
	}
	owners, err := s.live(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	next := map[string]time.Time{}
	eligible := 0
	var failures []error
	for _, row := range rows.Holders {
		if owners[row.Holder] {
			continue
		}
		since, seen := s.absent[row.Holder]
		if !seen {
			since = now
		}
		next[row.Holder] = since
		if !seen || now.Sub(since) < gitHolderGrace {
			continue
		}
		eligible++
		if s.mode == "enforce" {
			if err := s.service.ReleaseAbsentHolder(ctx, row.Holder, rows.AsOf); err != nil {
				failures = append(failures, err)
			}
		}
	}
	s.absent = next
	if eligible > 0 {
		s.log(fmt.Sprintf("[git-key-holders] mode=%s eligible=%d failed=%d", s.mode, eligible, len(failures)))
	}
	if len(failures) > 0 || s.host == nil {
		return errors.Join(failures...)
	}
	// The provisioning worker owns registered rows. Keep their public keys
	// protected until the worker acknowledges retirement on a later pass.
	for _, row := range rows.Holders {
		owners[row.Holder] = true
	}
	git, err := s.host()
	if err != nil {
		return err
	}
	count, err := git.SweepGatewayKeys(ctx, &s.cursor, owners, snapshotAt.Add(-gitHolderGrace), s.mode)
	if count > 0 {
		s.log(fmt.Sprintf("[gitea-key-gc] mode=%s eligible=%d", s.mode, count))
	}
	return err
}

// Read the live pod list directly. A stale informer, partial list or missing
// registry must never be interpreted as proof that an owner disappeared.
func (d *deploymentReconciler) liveGitHolders(ctx context.Context) (map[string]bool, error) {
	if d.k8s == nil {
		return nil, errors.New("gateway pod inventory requires a Kubernetes client")
	}
	roots, err := d.store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{})
	if err != nil {
		return nil, err
	}
	records, err := d.store.FleetRegistry.List(ctx, "")
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, root := range roots {
		ids[root.GatewayID] = true
	}
	live := map[string]bool{}
	for _, r := range records {
		ids[r.GatewayID] = true
		// Keep suspended guests too. An incomplete serving VM identity
		// cannot prove that a previously observed holder has disappeared.
		if r.VM == nil && !(value(r.Runtime) == "gce-vm" && r.Lifecycle == "serving") {
			continue
		}
		instance := textField(r.VM, "instanceId")
		if _, err := strconv.ParseUint(instance, 10, 64); err != nil || !guestID.MatchString(instance) {
			return nil, errors.New("incomplete gateway VM identity")
		}
		live[hosts.GatewayKeyOwnerID(r.GatewayID, compute.GatewayVMPodName(r.GatewayID, instance))] = true
	}
	if err := d.collectLiveGatewayPodHolders(ctx, ids, live); err != nil {
		return nil, err
	}
	return live, nil
}

func (d *deploymentReconciler) collectLiveGatewayPodHolders(ctx context.Context, ids map[string]bool, live map[string]bool) error {
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 || len(ids) == 0 {
		return errors.New("incomplete gateway pod inventory")
	}
	for _, ns := range namespaces {
		var pods struct {
			Metadata struct{ Continue string }
			Items    []struct{ Metadata struct{ Name string } }
		}
		if err := d.k8s.List(ctx, "/api/v1/namespaces/"+ns+"/pods", nil, &pods); err != nil {
			return err
		}
		if pods.Items == nil || pods.Metadata.Continue != "" {
			return errors.New("incomplete gateway pod inventory")
		}
		for _, pod := range pods.Items {
			name := pod.Metadata.Name
			if name == "" {
				return errors.New("missing gateway pod identity")
			}
			for id := range ids {
				if strings.HasPrefix(name, "octogee-gateway-"+id+"-") {
					live[hosts.GatewayKeyOwnerID(id, name)] = true
				}
			}
		}
	}
	return nil
}
