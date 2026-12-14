package main

import (
	"context"
	"testing"
)

func TestResolveCommand(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want commandMode
	}{
		{
			name: "direct binary",
			args: []string{"/usr/local/bin/octogee-fleet-controller"},
			want: cmdController,
		},
		{
			name: "explicit edge-default-backend subcommand",
			args: []string{"/usr/local/bin/octogee-fleet-controller", "edge-default-backend"},
			want: cmdEdgeDefaultBackend,
		},
		{
			name: "explicit sweep-expired subcommand",
			args: []string{"/usr/local/bin/octogee-fleet-controller", "sweep-expired"},
			want: cmdSweepExpired,
		},
		{
			name: "explicit migrate-platform-state subcommand",
			args: []string{"/usr/local/bin/octogee-fleet-controller", "migrate-platform-state"},
			want: cmdMigrate,
		},
		{name: "desktop publication", args: []string{"controller", "desktop-postgres"}, want: cmdDesktopPostgres},
		{name: "qualification", args: []string{"controller", "qualify-legacy-shared-recovery"}, want: cmdQualifyLegacy},
		{name: "reject extra arguments", args: []string{"controller", "sweep-expired", "extra"}, want: cmdUnknown},
		{name: "reject script paths", args: []string{"controller", "dist/fleet-controller/src/main.js"}, want: cmdUnknown},
		{name: "reject eval", args: []string{"node", "--eval", "sweepExpired()"}, want: cmdUnknown},
		{
			name: "unknown direct subcommand",
			args: []string{"/usr/local/bin/octogee-fleet-controller", "unknown-cmd"},
			want: cmdUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveCommand(tc.args)
			if got != tc.want {
				t.Fatalf("resolveCommand(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestUnknownCommandReturnsExit2(t *testing.T) {
	code := run(context.Background(), []string{"/usr/bin/tini", "--", "node", "-e", "process.exit(0)"})
	if code != 2 {
		t.Fatalf("expected exit code 2 for unsupported node eval, got %d", code)
	}
}
