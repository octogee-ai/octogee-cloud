package sqlitecli

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTextLiteralAndTableExistsAcrossDatabaseEncodings(t *testing.T) {
	t.Parallel()
	const tricky = "a'1\n.dot\rend"
	for _, enc := range []string{"UTF-8", "UTF-16le", "UTF-16be"} {
		t.Run(enc, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "encoded.sqlite")
			initSQL := "PRAGMA encoding = '" + enc + "';\n" +
				"CREATE TABLE cron_jobs (id INTEGER PRIMARY KEY, body TEXT NOT NULL);\n" +
				"INSERT INTO cron_jobs (id, body) VALUES (1, " + TextLiteral(tricky) + ");\n"
			cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath)
			cmd.Stdin = strings.NewReader(initSQL)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("seed %s db: %v %s", enc, err, out)
			}

			ok, err := TableExists(context.Background(), dbPath, "cron_jobs", Options{ReadOnly: true})
			if err != nil || !ok {
				t.Fatalf("TableExists(%s, cron_jobs) = %v, %v; want true, nil", enc, ok, err)
			}
			missing, err := TableExists(context.Background(), dbPath, "other_table", Options{ReadOnly: true})
			if err != nil || missing {
				t.Fatalf("TableExists(%s, other_table) = %v, %v; want false, nil", enc, missing, err)
			}

			type row struct {
				ID   int    `json:"id"`
				Body string `json:"body"`
			}
			rows, err := QueryJSON[row](
				context.Background(),
				dbPath,
				"SELECT id, body FROM cron_jobs WHERE body = "+TextLiteral(tricky),
				Options{ReadOnly: true},
			)
			if err != nil || len(rows) != 1 || rows[0].Body != tricky {
				t.Fatalf("QueryJSON(%s) = %+v, %v", enc, rows, err)
			}
		})
	}
}

func startConcurrentWALHolder(t *testing.T, dbPath string) (release func()) {
	t.Helper()
	cmd := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	script := "PRAGMA busy_timeout = 5000;\n" +
		"BEGIN IMMEDIATE;\n" +
		"INSERT INTO items (v) VALUES ('concurrent');\n" +
		"COMMIT;\n" +
		"BEGIN IMMEDIATE;\n" +
		"SELECT 'HELD';\n"
	if _, err := io.WriteString(stdin, script); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stdout)
	ready := make(chan bool, 1)
	go func() {
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "HELD") {
				ready <- true
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("concurrent WAL holder exited before acquiring lock")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent WAL holder")
	}
	return func() {
		_, _ = io.WriteString(stdin, "COMMIT;\n.quit\n")
		_ = stdin.Close()
		_ = cmd.Wait()
	}
}

func TestReadOnlyWALFallbackPreservesConcurrentWriterSidecars(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"query", "backup"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "store.sqlite")
			seed := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-init", "/dev/null", dbPath,
				"PRAGMA journal_mode = WAL; CREATE TABLE items (v TEXT); INSERT INTO items VALUES ('seed');",
			)
			if out, err := seed.CombinedOutput(); err != nil {
				t.Fatalf("seed wal db: %v %s", err, out)
			}
			_ = os.Remove(dbPath + "-shm")
			_ = os.Remove(dbPath + "-wal")

			binDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "rw-entered")
			ack := filepath.Join(dir, "rw-proceed")
			shimPath := filepath.Join(binDir, "sqlite3")
			shim := "#!/bin/sh\n" +
				"case \"$*\" in\n" +
				"  *mode=ro*)\n" +
				"    if [ ! -e \"" + dbPath + "-shm\" ]; then\n" +
				"      echo 'Error: unable to open database file' >&2\n" +
				"      exit 1\n" +
				"    fi\n" +
				"    ;;\n" +
				"  *mode=rw*)\n" +
				"    touch \"" + marker + "\"\n" +
				"    while [ ! -f \"" + ack + "\" ]; do sleep 0.01; done\n" +
				"    ;;\n" +
				"esac\n" +
				"exec /usr/bin/sqlite3 \"$@\"\n"
			if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
				t.Fatal(err)
			}

			var releaseHolder func()
			holderDone := make(chan struct{})
			go func() {
				defer close(holderDone)
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(marker); err == nil {
						releaseHolder = startConcurrentWALHolder(t, dbPath)
						_ = os.WriteFile(ack, []byte("ok"), 0o600)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()
			t.Cleanup(func() {
				_ = os.WriteFile(ack, []byte("ok"), 0o600)
				<-holderDone
				if releaseHolder != nil {
					releaseHolder()
				}
			})

			lookup := func(k string) string {
				if k == "PATH" {
					return binDir + ":/usr/bin:/bin"
				}
				return ""
			}
			if op == "query" {
				type itemRow struct {
					V string `json:"v"`
				}
				rows, err := QueryJSON[itemRow](context.Background(), dbPath, "SELECT v FROM items ORDER BY rowid", Options{
					ReadOnly:  true,
					LookupEnv: lookup,
				})
				if err != nil || len(rows) < 1 {
					t.Fatalf("QueryJSON fallback failed: rows=%+v err=%v", rows, err)
				}
			} else {
				target := filepath.Join(dir, "backup.sqlite")
				if err := Backup(context.Background(), dbPath, target, 5000, lookup); err != nil {
					t.Fatalf("Backup fallback failed: %v", err)
				}
			}

			<-holderDone
			if releaseHolder == nil {
				t.Fatal("expected mode=rw WAL recovery fallback to be entered")
			}
			for _, ext := range []string{"-shm", "-wal"} {
				if _, err := os.Stat(dbPath + ext); err != nil {
					t.Fatalf("live concurrent sidecar %s was unlinked: %v", dbPath+ext, err)
				}
			}
			releaseHolder()
			releaseHolder = nil

			type itemRow struct {
				V string `json:"v"`
			}
			rows, err := QueryJSON[itemRow](context.Background(), dbPath, "SELECT v FROM items ORDER BY rowid", Options{ReadOnly: true})
			if err != nil || len(rows) != 2 || rows[1].V != "concurrent" {
				t.Fatalf("concurrent write lost after fallback: rows=%+v err=%v", rows, err)
			}
		})
	}
}
