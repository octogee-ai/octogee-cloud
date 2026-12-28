package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
)

func TestPrintsATokenTheAdminAPIAccepts(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "operator.pem")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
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
