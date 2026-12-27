package provisioner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrokerTokenExpiriesReportAnUnreadableDirectory(t *testing.T) {
	notADirectory := filepath.Join(t.TempDir(), "expiry")
	if err := os.WriteFile(notADirectory, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	if got := readBrokerTokenExpiries(notADirectory, func(m string) { logs = append(logs, m) }); len(got) != 0 {
		t.Fatalf("expiries %+v", got)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "expiry metadata read failed") {
		t.Fatalf("an unreadable expiry directory was not reported: %v", logs)
	}
}

func TestDepartedUserRemovalFailsWhenItsTokenExpiriesCannotBeRemoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, expiryDir string)
	}{
		{"expiry directory unreadable", func(t *testing.T, expiryDir string) {
			if err := os.MkdirAll(filepath.Dir(expiryDir), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(expiryDir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"expiry record cannot be removed", func(t *testing.T, expiryDir string) {
			if err := os.MkdirAll(expiryDir, 0o700); err != nil {
				t.Fatal(err)
			}
			record := `{"refId":"agent-model-token-octogee-alice-coach","expiresAt":2000}`
			if err := os.WriteFile(filepath.Join(expiryDir, "model.json"), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(expiryDir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(expiryDir, 0o700) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("directory permissions do not bind root")
			}
			openclawDir := t.TempDir()
			tc.prepare(t, brokerTokenExpiryDirectory(openclawDir))
			if err := RemoveDepartedUserFileState(openclawDir, "alice", func(string) {}); err == nil {
				t.Fatal("removal reported success while the user's token expiries remained")
			}
		})
	}
}

func TestDepartedUserRemovalReportsMalformedExpiryRecordsAndToleratesNone(t *testing.T) {
	openclawDir := t.TempDir()
	expiryDir := brokerTokenExpiryDirectory(openclawDir)
	if err := RemoveDepartedUserFileState(openclawDir, "alice", func(string) {}); err != nil {
		t.Fatalf("a pod that never recorded an expiry failed removal: %v", err)
	}
	if err := os.MkdirAll(expiryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(expiryDir, "malformed.json"), []byte(`{"refId":"octogee-alice-coach","expiresAt":2000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	if err := RemoveDepartedUserFileState(openclawDir, "alice", func(m string) { logs = append(logs, m) }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "malformed.json") {
		t.Fatalf("malformed record was not reported: %v", logs)
	}
	if _, err := os.Stat(filepath.Join(expiryDir, "malformed.json")); err != nil {
		t.Fatalf("malformed record of no known agent was removed: %v", err)
	}
}
