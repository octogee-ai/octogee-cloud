// Command sweep-orphaned-vms reports terminated computers with no platform
// references. Only an explicit --apply permits removal.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/internal/operator"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func parse(args []string) (string, bool, error) {
	var env string
	var apply bool
	for _, arg := range args {
		switch {
		case arg == "--apply" && !apply:
			apply = true
		case (arg == "--env=test" || arg == "--env=prod") && env == "":
			env = strings.TrimPrefix(arg, "--env=")
		default:
			return "", false, fmt.Errorf("unexpected argument %q", arg)
		}
	}
	if env == "" {
		return "", false, errors.New("expected --env=test or --env=prod")
	}
	return env, apply, nil
}

type instance struct{ ID, Name, Zone, Owner, LastStopTimestamp string }

func decode(raw []byte, prefix string) (instance, error) {
	var row struct {
		ID, Name, Zone, Status, LastStopTimestamp string
		Metadata                                  struct{ Items []struct{ Key, Value string } }
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return instance{}, err
	}
	zone := path.Base(row.Zone)
	if row.ID == "" || !strings.HasPrefix(row.Name, prefix) || row.Status != "TERMINATED" || zone == "." || zone == ".." || zone == "/" {
		return instance{}, errors.New("invalid or out-of-scope terminated VM")
	}
	vm := instance{ID: row.ID, Name: row.Name, Zone: zone, LastStopTimestamp: row.LastStopTimestamp}
	for _, item := range row.Metadata.Items {
		if item.Key == "octogee-owner-uid" {
			vm.Owner = item.Value
		}
	}
	return vm, nil
}

func reason(ctx context.Context, store *platformstate.Store, vm instance) (string, error) {
	parked, err := store.Users.FindByVMInstanceID(ctx, vm.ID)
	if err != nil {
		return "", err
	}
	if parked != nil {
		return "parked", nil
	}
	gateway, err := store.FleetRegistry.FindByVMInstanceID(ctx, vm.ID)
	if err != nil {
		return "", err
	}
	if gateway != nil {
		return "gateway", nil
	}
	if vm.Owner == "" {
		return "no-owner", nil
	}
	owner, err := store.Users.Get(ctx, vm.Owner)
	if err != nil {
		return "", err
	}
	if owner != nil {
		return "owner-active", nil
	}
	return "owner-gone", nil
}

func compute(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gcloud", append([]string{"compute", "instances"}, args...)...)
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

func sweep(ctx context.Context, store *platformstate.Store, target operator.Deployment, apply bool, out io.Writer) error {
	prefix := "octogee-computer-" + target.Environment + "-"
	project := "--project=" + target.Project
	raw, err := compute(ctx, "list", project, "--filter=name~^"+prefix+" AND status=TERMINATED", "--format=json")
	if err != nil {
		return err
	}
	var rows []json.RawMessage
	if err = json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	if rows == nil {
		return errors.New("missing VM inventory")
	}
	fmt.Fprintf(out, "%d TERMINATED %s* instance(s) in %s\n", len(rows), prefix, target.Project)
	var planned []instance
	for _, row := range rows {
		vm, err := decode(row, prefix)
		if err != nil {
			return err
		}
		why, err := reason(ctx, store, vm)
		if err != nil {
			return err
		}
		action := "keep"
		if why == "no-owner" || why == "owner-gone" {
			planned = append(planned, vm)
			action = "delete"
		}
		fmt.Fprintf(out, "%s %s (%s, %s): %s owner=%s\n", action, vm.Name, vm.Zone, vm.LastStopTimestamp, why, vm.Owner)
	}
	if !apply {
		fmt.Fprintln(out, "dry run; pass --apply to delete")
		return nil
	}
	for _, vm := range planned {
		err := store.WithVMClaim(ctx, target.Project, vm.Zone, vm.Name, func(ctx context.Context, tx *platformstate.Store) error {
			why, err := reason(ctx, tx, vm)
			if err != nil {
				return err
			}
			if why != "no-owner" && why != "owner-gone" {
				return fmt.Errorf("%s now has a reference: %s", vm.Name, why)
			}
			zone := "--zone=" + vm.Zone
			raw, err := compute(ctx, "describe", vm.Name, zone, project, "--format=json")
			if err != nil {
				return err
			}
			now, err := decode(raw, prefix)
			if err != nil || now != vm {
				return fmt.Errorf("refusing to remove changed VM %s", vm.Name)
			}
			if _, err = compute(ctx, "delete", vm.Name, zone, project, "--quiet"); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "deleted %d instance(s)\n", len(planned))
	return nil
}

func run(ctx context.Context) error {
	env, apply, err := parse(os.Args[1:])
	if err != nil {
		return err
	}
	target, err := operator.SelectDeployment(env)
	if err != nil {
		return err
	}
	store, err := target.Open(ctx)
	if err != nil {
		return err
	}
	defer store.Close()
	return sweep(ctx, store, target, apply, os.Stdout)
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	err := run(ctx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
