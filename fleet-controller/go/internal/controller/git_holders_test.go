package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/provisioningsync"
)

type fixtureHolders struct {
	snapshot provisioningsync.GitHolderSnapshot
	releases []string
}

func (f *fixtureHolders) GitHolders(context.Context) (provisioningsync.GitHolderSnapshot, error) {
	return f.snapshot, nil
}
func (f *fixtureHolders) ReleaseAbsentHolder(_ context.Context, holder string, asOf time.Time) error {
	if asOf != f.snapshot.AsOf {
		return errors.New("wrong clock")
	}
	f.releases = append(f.releases, holder)
	return nil
}

func TestGitHoldersRequireTwoCompleteObservations(t *testing.T) {
	now := time.Unix(100, 0)
	holders := &fixtureHolders{snapshot: provisioningsync.GitHolderSnapshot{AsOf: time.Unix(90, 0), Holders: []struct{ Holder, GatewayID string }{{"gw/current", "gw"}, {"gw/old", "gw"}}}}
	current := map[string]bool{"gw/current": true}
	incomplete := false
	sweep := gitHolderSweep{mode: "enforce", service: holders, now: func() time.Time { return now }, log: func(string) {}, live: func(context.Context) (map[string]bool, error) {
		if incomplete {
			return nil, errors.New("partial list")
		}
		return current, nil
	}}
	tick := func(step time.Duration) {
		t.Helper()
		now = now.Add(step)
		if err := sweep.tick(t.Context()); (err != nil) != incomplete {
			t.Fatalf("tick: %v", err)
		}
		if len(holders.releases) != 0 {
			t.Fatalf("premature release %v", holders.releases)
		}
	}
	tick(0)
	tick(9 * time.Minute)
	current["gw/old"] = true
	tick(time.Minute)
	delete(current, "gw/old")
	tick(time.Hour)
	incomplete = true
	tick(time.Hour)
	incomplete = false
	sweep.mode = "dry-run"
	tick(time.Minute)
	sweep.mode = "enforce"
	if err := sweep.tick(t.Context()); err != nil || len(holders.releases) != 1 || holders.releases[0] != "gw/old" {
		t.Fatalf("release: %v %v", holders.releases, err)
	}
}
