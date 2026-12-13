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
		{
			name: "tini node platform-state-migrate job command",
			args: []string{"/usr/bin/tini", "--", "node", "dist/fleet-controller/src/platform-state-migrate.js"},
			want: cmdMigrate,
		},
		{
			name: "tini node controller entrypoint",
			args: []string{"/usr/bin/tini", "--", "node", "dist/fleet-controller/src/main.js"},
			want: cmdController,
		},
		{
			name: "tini node edge-default-backend chart command",
			args: []string{
				"/usr/bin/tini", "--", "node", "-e",
				`const http = require("node:http"); if (req.url === "/healthz") ... res.end("404 not found\n"); server.listen(8080, "0.0.0.0");`,
			},
			want: cmdEdgeDefaultBackend,
		},
		{
			name: "tini node platform-state-expiry cronjob command",
			args: []string{
				"/usr/bin/tini", "--", "node", "--input-type=module", "--eval",
				`import { platformStateStoreForDeploymentTarget } from '@octogee/core/platform-state'; const expired = await store.sweepExpired(Date.now(), 500);`,
			},
			want: cmdSweepExpired,
		},
		{
			name: "node direct edge-default-backend",
			args: []string{"node", "-e", `if (req.url === "/healthz") return "ok\n"; return "404 not found\n";`},
			want: cmdEdgeDefaultBackend,
		},
		{
			name: "unknown node eval refused cleanly",
			args: []string{"/usr/bin/tini", "--", "node", "-e", `console.log(1+1)`},
			want: cmdUnknown,
		},
		{
			name: "unknown non-node command under tini",
			args: []string{"/usr/bin/tini", "--", "sh", "-c", "id"},
			want: cmdUnknown,
		},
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
