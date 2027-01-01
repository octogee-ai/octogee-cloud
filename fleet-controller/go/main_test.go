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
		{name: "Gitea access", args: []string{"controller", "verify-gitea"}, want: cmdVerifyGitea},
		{name: "qualification", args: []string{"controller", "qualify-legacy-shared-recovery"}, want: cmdQualifyLegacy},
		{name: "explicit controller subcommand", args: []string{"/usr/local/bin/octogee-fleet-controller", "controller"}, want: cmdController},
		{name: "reject empty argv", args: []string{}, want: cmdUnknown},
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
	if emptyCode := run(context.Background(), nil); emptyCode != 2 {
		t.Fatalf("expected exit code 2 for empty argv, got %d", emptyCode)
	}
}

func TestRunSubcommandDispatch(t *testing.T) {
	if code := run(context.Background(), []string{"octogee-fleet-controller", "qualify-legacy-shared-recovery"}); code != 0 {
		t.Fatalf("expected exit code 0 for legacy shared recovery qualification, got %d", code)
	}
	t.Setenv("PLATFORM_DB_HOST", "")
	t.Setenv("PLATFORM_DB_PORT", "")
	t.Setenv("DEPLOYMENT_TARGET_ID", "")
	t.Setenv("DEFAULT_BACKEND_ADDR", "invalid-addr")
	for _, sub := range []string{"desktop-postgres", "sweep-expired", "migrate-platform-state", "edge-default-backend"} {
		if code := run(context.Background(), []string{"octogee-fleet-controller", sub}); code != 1 {
			t.Fatalf("expected exit code 1 for failing %s, got %d", sub, code)
		}
	}
}
