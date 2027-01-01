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
	run := func(paddings ...string) scripttest.Result {
		return scripttest.Script{Path: "/bin/sh", Args: append([]string{"-c", `unset HOME TMPDIR OLDPWD; for padding; do gh "$padding" || echo "exit $?"; done`, "sh"}, paddings...), Dir: "/", Tools: map[string]func(scripttest.Call) scripttest.Reply{
			"gh": func(scripttest.Call) scripttest.Reply { return scripttest.Out(answer) },
		}}.Run(t)
	}
	length := func(call scripttest.Call) int {
		sent, err := json.Marshal(call)
		if err != nil {
			t.Fatal(err)
		}
		return len(sent)
	}
	empty := length(run("").Calls[0])
	var lengths []int
	var paddings []string
	for _, buffer := range []int{4096, 8192, 16384} {
		for shift := -3; shift <= 3; shift++ {
			lengths = append(lengths, buffer+shift)
			paddings = append(paddings, strings.Repeat("x", buffer+shift-empty))
		}
	}
	result := run(paddings...)
	for i, want := range lengths {
		if got := length(result.Calls[i]); got != want {
			t.Errorf("call %d was %d bytes, want %d", i, got, want)
		}
	}
	if result.Stdout != strings.Repeat(answer, len(lengths)) {
		t.Errorf("%d bytes of the answers to %d calls, want %d", len(result.Stdout), len(result.Calls), len(answer)*len(lengths))
	}
}
