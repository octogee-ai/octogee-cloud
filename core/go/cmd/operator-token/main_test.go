package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
)

func operatorKey(t *testing.T, path string) ed25519.PublicKey {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return public
}

func TestPrintsATokenTheAdminAPIAccepts(t *testing.T) {
	key := filepath.Join(t.TempDir(), "operator.pem")
	public := operatorKey(t, key)
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		environment       string
		args              []string
		subject, audience string
	}{
		"named operator":        {"", []string{key, "ada", "--audience", "kind"}, "ada", "kind"},
		"current user":          {"", []string{"--audience=kind", key}, current.Username, "kind"},
		"environment audience":  {"prod", []string{key, "ada"}, "ada", "prod"},
		"flag over environment": {"prod", []string{key, "ada", "--audience=test"}, "ada", "test"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FLEET_OPERATOR_TOKEN_AUDIENCE", test.environment)
			var stdout, stderr bytes.Buffer
			if code := run(test.args, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			token := strings.TrimSpace(stdout.String())
			verify := func(audience string, at time.Time) (string, error) {
				return k8sauth.VerifyOperatorToken(token, public, at, k8sauth.VerifyOperatorTokenOptions{Audience: audience, HasAudience: true})
			}
			if subject, err := verify(test.audience, time.Now()); err != nil || subject != test.subject {
				t.Errorf("verified as %q, %v", subject, err)
			}
			if _, err := verify("another-environment", time.Now()); err == nil {
				t.Error("the token is accepted by another environment")
			}
			if _, err := verify(test.audience, time.Now().Add(12*time.Minute)); err == nil {
				t.Error("the token outlives ten minutes")
			}
		})
	}
}

func TestInstallerStatusMovesAnOldInstallToThisCommand(t *testing.T) {
	bin := t.TempDir()
	for tool, script := range map[string]string{"kubectl": "#!/bin/sh\n", "aws": "#!/bin/sh\necho 123456789012\n", "git": "#!/bin/sh\necho 0123456789abcdef0123456789abcdef01234567\n"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("GCP_PROJECT", "example-project")
	t.Setenv("AWS_REGION", "east")
	for platform, name := range map[string]string{"kind": "octogee", "gke": "example-project", "eks": "123456789012-east"} {
		t.Run(platform, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("OCTOGEE_"+strings.ToUpper(platform)+"_STATE", root)
			state := filepath.Join(root, name)
			public := operatorKey(t, filepath.Join(state, "secrets/operator.pem"))
			config := filepath.Join(state, "fleet-config.json")
			status := func(before string) []byte {
				if err := os.WriteFile(config, []byte(before), 0o600); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("../../../../scripts/ops/"+platform+"-install.sh", "status").CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				after, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				return after
			}
			var fleet struct {
				Environments map[string]struct{ TokenCommand []string }
			}
			if err := json.Unmarshal(status(`{"environments":{"x":{"tokenCommand":["node","/old/scripts/ops/operator-token.mjs"]}}}`), &fleet); err != nil {
				t.Fatal(err)
			}
			command := fleet.Environments[platform].TokenCommand
			if len(command) == 0 {
				t.Fatal("no token command")
			}
			token, err := exec.Command(command[0], command[1:]...).Output()
			if err != nil {
				t.Fatal(err)
			}
			options := k8sauth.VerifyOperatorTokenOptions{Audience: platform, HasAudience: true}
			if _, err := k8sauth.VerifyOperatorToken(strings.TrimSpace(string(token)), public, time.Now(), options); err != nil {
				t.Error(err)
			}
			custom := `{"environments":{"mine":{}}}`
			if after := status(custom); string(after) != custom {
				t.Errorf("status rewrote a configuration it did not need to: %s", after)
			}
		})
	}
}

func TestRefusesUnusableArguments(t *testing.T) {
	t.Setenv("FLEET_OPERATOR_TOKEN_AUDIENCE", "")
	for name, test := range map[string]struct {
		args   []string
		code   int
		reason string
	}{
		"nothing":             {nil, 2, "Usage:"},
		"too many":            {[]string{"key.pem", "ada", "bob"}, 2, "Usage:"},
		"no audience":         {[]string{"key.pem", "--audience"}, 2, "--audience requires a non-empty value"},
		"empty audience":      {[]string{"key.pem", "--audience="}, 2, "--audience requires a non-empty value"},
		"flag for audience":   {[]string{"key.pem", "--audience", "--env"}, 2, "--audience requires a non-empty value"},
		"unknown option":      {[]string{"key.pem", "--unknown"}, 2, "Unknown option: --unknown"},
		"unreadable key file": {[]string{filepath.Join(t.TempDir(), "missing.pem")}, 1, "missing.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(test.args, &stdout, &stderr); code != test.code || !strings.Contains(stderr.String(), test.reason) || stdout.Len() != 0 {
				t.Errorf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
		})
	}
}
