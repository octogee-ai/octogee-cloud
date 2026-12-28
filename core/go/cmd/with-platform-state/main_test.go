package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	registry = `{"schemaVersion":1,"activeTargets":{"test":"test-central"},"targets":{"test-central":{
 "environment":"test","lifecycle":"active","clusterProjectId":"example","region":"east","clusterName":"gateways","namespace":"sandbox"}}}`
	kubectl = `#!/bin/sh
printf '%s\n' "$*" >> "$CLUSTER/calls"
[ "$1 $2 $3 $4" = "--context gke_example_east_gateways --namespace sandbox" ] || exit 9
shift 4
case "$1 $2" in
  "get deployment") cat "$CLUSTER/deployment" ;;
  "get secret") cat "$CLUSTER/secret" ;;
  "run "*) for arg; do case "$arg" in --overrides=*) printf '%s' "${arg#--overrides=}" > "$CLUSTER/pod" ;; esac; done ;;
  "wait --for=create") touch "$CLUSTER/created" ;;
  "wait --for=condition=Ready") [ -f "$CLUSTER/created" ] && [ ! -f "$CLUSTER/unready" ] ;;
  "port-forward "*) [ ! -f "$CLUSTER/unreachable" ] || exit 1; echo "Forwarding from 127.0.0.1:43210 -> 15432"; exec sleep 60 ;;
  "delete pod") [ ! -f "$CLUSTER/undeletable" ] ;;
  *) exit 9 ;;
esac
`
)

type cluster struct {
	t   *testing.T
	dir string
}

func deployed(t *testing.T, runtime string, secret map[string]string) cluster {
	t.Helper()
	c := cluster{t, t.TempDir()}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(kubectl), 0o700); err != nil {
		t.Fatal(err)
	}
	encoded := map[string][]byte{}
	for key, value := range secret {
		encoded[key] = []byte(value)
	}
	data, err := json.Marshal(map[string]any{"data": encoded})
	if err != nil {
		t.Fatal(err)
	}
	c.write("secret", string(data))
	c.write("deployment", `{"metadata":{"annotations":{"octogee.com/desktop-publication-runtime":"`+runtime+`"}},
 "spec":{"template":{"spec":{"containers":[{"name":"glm-controller","image":"fleet@sha256:abc"}]}}}}`)
	c.write("targets", registry)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CLUSTER", c.dir)
	t.Setenv("OCTOGEE_DEPLOYMENT_TARGETS", filepath.Join(c.dir, "targets"))
	t.Setenv("DEPLOYMENT_TARGET_ID", "")
	return c
}

func (c cluster) write(name, data string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, name), []byte(data), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c cluster) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(c.dir, name))
	return string(data)
}

func (c cluster) closed() bool {
	calls := c.read("calls")
	return strings.Count(calls, " run platform-state-fleet-") == strings.Count(calls, " delete pod platform-state-fleet-")
}

func credentials(overrides ...string) map[string]string {
	secret := map[string]string{"host": "10.89.0.11", "database": "platform", "runtime-user": "runtime", "runtime-password": "hunter2", "sslmode": "require"}
	for i := 0; i < len(overrides); i += 2 {
		secret[overrides[i]] = overrides[i+1]
	}
	return secret
}

func TestRunsTheCommandAgainstTheDeployedDatabase(t *testing.T) {
	for name, test := range map[string]struct {
		secret   map[string]string
		identity string
	}{
		"encrypted":                {credentials(), ""},
		"verified by host":         {credentials("sslmode", "verify-full", "ca-cert", "pem"), "10.89.0.11"},
		"verified by its own name": {credentials("sslmode", "verify-full", "ca-cert", "pem", "tls-server-identity", "db.example"), "db.example"},
	} {
		t.Run(name, func(t *testing.T) {
			c := deployed(t, "go", test.secret)
			code, err := run(t.Context(), []string{"--", "--env=test", "--", "sh", "-c", `env | grep ^PLATFORM_DB_ > "$CLUSTER/env"; exit 3`})
			if err != nil || code != 3 {
				t.Fatalf("exit %d, error %v", code, err)
			}
			got := strings.Split(strings.TrimSpace(c.read("env")), "\n")
			slices.Sort(got)
			want := []string{
				"PLATFORM_DB_CA_CERT=" + test.secret["ca-cert"], "PLATFORM_DB_HOST=127.0.0.1", "PLATFORM_DB_NAME=platform", "PLATFORM_DB_PASSWORD=hunter2",
				"PLATFORM_DB_PORT=43210", "PLATFORM_DB_SSLMODE=" + test.secret["sslmode"], "PLATFORM_DB_TLS_SERVER_IDENTITY=" + test.identity, "PLATFORM_DB_USER=runtime",
			}
			if !slices.Equal(got, want) {
				t.Errorf("the command saw %q, want %q", got, want)
			}
			if strings.Contains(c.read("pod"), "10.89.0.11") || strings.Contains(c.read("calls"), "hunter2") {
				t.Error("database credentials were copied into the relay pod or a kubectl command line")
			}
			if !c.closed() {
				t.Error("the relay pod was left behind")
			}
		})
	}
}

func TestRemovesTheRelayWhenTheCommandCannotRun(t *testing.T) {
	for _, failure := range []string{"unready", "unreachable", "undeletable", "missing command"} {
		t.Run(failure, func(t *testing.T) {
			c := deployed(t, "go", credentials())
			c.write(failure, "")
			command := []string{"--env=test", "--", "true"}
			if failure == "missing command" {
				command[2] = "octogee-no-such-command"
			}
			if code, err := run(t.Context(), command); err == nil || code != 1 {
				t.Fatalf("exit %d, error %v", code, err)
			}
			if !strings.Contains(c.read("calls"), " run ") || !c.closed() {
				t.Errorf("the relay pod was not removed:\n%s", c.read("calls"))
			}
		})
	}
}

func TestRemovesTheRelayWhenInterrupted(t *testing.T) {
	c := deployed(t, "go", credentials())
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	started := filepath.Join(c.dir, "started")
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				interrupt()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if code, _ := run(ctx, []string{"--env=test", "--", "sh", "-c", `touch "$CLUSTER/started"; exec sleep 60`}); code == 0 {
		t.Error("an interrupted command reported success")
	}
	if !strings.Contains(c.read("calls"), " run ") || !c.closed() {
		t.Errorf("the relay pod was not removed:\n%s", c.read("calls"))
	}
}

func TestRefusesBeforeStartingARelay(t *testing.T) {
	for name, test := range map[string]struct {
		runtime string
		secret  map[string]string
		args    []string
		code    int
		reason  string
	}{
		"plaintext database":       {"go", credentials("sslmode", "disable"), nil, 1, "SSL mode disable"},
		"unusable address":         {"go", credentials("host", "db;rm"), nil, 1, "address is invalid"},
		"empty password":           {"go", credentials("runtime-password", " "), nil, 1, "runtime-password"},
		"controller with no relay": {"legacy", credentials(), nil, 1, "no database relay"},
		"unknown environment":      {"go", credentials(), []string{"--env=staging", "--", "true"}, 2, "--env must be test or prod"},
		"no environment":           {"go", credentials(), []string{"--", "true"}, 2, "--env must be test or prod"},
		"no command":               {"go", credentials(), []string{"--env=test", "--"}, 2, "a command to run is required"},
		"unknown option":           {"go", credentials(), []string{"--env=test", "--force", "--", "true"}, 2, "Unknown arg: --force"},
	} {
		t.Run(name, func(t *testing.T) {
			c := deployed(t, test.runtime, test.secret)
			args := test.args
			if args == nil {
				args = []string{"--env=test", "--", "true"}
			}
			code, err := run(t.Context(), args)
			if err == nil || code != test.code || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("exit %d, error %v", code, err)
			}
			if strings.Contains(c.read("calls"), " run ") {
				t.Error("a relay pod was started")
			}
		})
	}
}
