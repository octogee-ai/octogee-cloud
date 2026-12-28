package scripttest_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// A JSON decoder stops at the closing brace. On Linux, a call that filled its buffer exactly left the final newline unread and lost a large answer.
func TestACallOfAnyLengthIsAnswered(t *testing.T) {
	answer := strings.Repeat("answer ", 100_000)
	run := func(padding string) scripttest.Result {
		return scripttest.Script{Path: "/bin/sh", Args: []string{"-c", `unset HOME TMPDIR OLDPWD; gh "$1"`, "sh", padding}, Dir: "/", Tools: map[string]func(scripttest.Call) scripttest.Reply{
			"gh": func(scripttest.Call) scripttest.Reply { return scripttest.Out(answer) },
		}}.Run(t)
	}
	for _, length := range []int{4096, 8192, 16384} {
		for range 3 {
			first := run("")
			sent, err := json.Marshal(first.Calls[0])
			if err != nil {
				t.Fatal(err)
			}
			for shift := -3; shift <= 3; shift++ {
				if result := run(strings.Repeat("x", length-len(sent)+shift)); result.Exit != 0 || result.Stdout != answer {
					got, _ := json.Marshal(result.Calls[0])
					t.Errorf("a call of %d bytes: exit %d, %d bytes of the answer", len(got), result.Exit, len(result.Stdout))
				}
			}
		}
	}
}
