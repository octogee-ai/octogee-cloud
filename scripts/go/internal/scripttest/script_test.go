package scripttest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFakeCommandsReadAllInputAndAnswerFromTheTest(t *testing.T) {
	script := filepath.Join(t.TempDir(), "sample.sh")
	if err := os.WriteFile(script, []byte(`set -euo pipefail
head -c 300000 /dev/zero | tr '\0' x | remote put --name first
for n in 1 2 3; do remote next; done
remote refuse --name=second || echo "refused with $?"
env | grep -c SECRET || true
remote store -n here key --value=<(printf secret)
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AMBIENT_SECRET", "leaked")
	turn := 0
	result := Script{Path: script, Tools: map[string]func(Call) Reply{"remote": func(call Call) Reply {
		switch {
		case call.Has("next"):
			turn++
			return Out(strings.Repeat("+", turn) + "\n")
		case call.Has("refuse"):
			return Reply{Stderr: "no\n", Exit: 7}
		}
		return Reply{}
	}}}.Run(t).Succeeded(t)
	if want := "+\n++\n+++\nrefused with 7\n0\n"; result.Stdout != want || result.Stderr != "no\n" {
		t.Errorf("output %q and %q, want %q", result.Stdout, result.Stderr, want)
	}
	if got := len(result.Calls[0].Stdin); got != 300000 {
		t.Errorf("the fake read %d bytes of its input", got)
	}
	if result.Calls[0].Flag("--name") != "first" || result.Calls[4].Flag("--name") != "second" {
		t.Errorf("flags were not parsed: %v", result.Calls)
	}
	result.Ordered(t, "put", "next", "refuse", "store")
	if last := result.Calls[5]; !slices.Equal(last.Operands("-n"), []string{"store", "key"}) || last.Files[last.Flag("--value")] != "secret" {
		t.Errorf("operands %v and files %v", last.Operands("-n"), last.Files)
	}
}
