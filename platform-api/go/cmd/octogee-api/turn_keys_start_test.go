package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestStartWithTurnCapabilityKeys runs the server process. A key list it cannot
// read in full must stop it: a key that is skipped refuses every turn signed
// with it.
func TestStartWithTurnCapabilityKeys(t *testing.T) {
	if os.Getenv("RUN_SERVER_PROCESS") == "1" {
		main()
		return
	}
	publicKey := func() string {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	}
	older, newer := publicKey(), publicKey()
	cut, _, _ := strings.Cut(older, "-----END")
	for name, tc := range map[string]struct {
		keys   string
		starts bool
	}{
		"comma between keys":        {older + "," + newer, true},
		"line break between keys":   {older + newer, true},
		"escaped line breaks":       {strings.ReplaceAll(older+","+newer, "\n", `\n`), true},
		"no key":                    {"not a key", false},
		"only commas":               {" , ", false},
		"older key cut short":       {cut + "," + newer, false},
		"newer key cut short":       {newer + "," + cut, false},
		"older key without framing": {strings.Split(older, "\n")[1] + "," + newer, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartWithTurnCapabilityKeys$")
			cmd.Env = []string{
				"RUN_SERVER_PROCESS=1", "PORT=0", "HOME=" + t.TempDir(), "TURN_CAPABILITY_ENFORCE=true", "TURN_CAPABILITY_PUBLIC_KEYS=" + tc.keys,
				"PLATFORM_DB_HOST=127.0.0.1", "PLATFORM_DB_PORT=1", "PLATFORM_DB_SSLMODE=disable", "PLATFORM_DB_NAME=unused", "PLATFORM_DB_USER=unused", "PLATFORM_DB_PASSWORD=unused",
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = cmd.Stdout
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			listening := false
			for lines := bufio.NewScanner(out); !listening && lines.Scan(); {
				log.WriteString(lines.Text() + "\n")
				listening = strings.Contains(lines.Text(), "server listening")
			}
			if listening {
				cancel()
			}
			_ = cmd.Wait()
			if listening != tc.starts {
				t.Fatalf("server started = %v, want %v:\n%s", listening, tc.starts, log.String())
			}
			if !tc.starts && (cmd.ProcessState.ExitCode() != 1 || !strings.Contains(log.String(), "Invalid turn capability public key configuration") || strings.Contains(log.String(), "panic")) {
				t.Errorf("exit code %d, want 1 and a message that names the setting:\n%s", cmd.ProcessState.ExitCode(), log.String())
			}
		})
	}
}
