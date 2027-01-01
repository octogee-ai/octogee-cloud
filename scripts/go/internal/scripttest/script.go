// Package scripttest runs repository scripts against fake commands whose behavior is a Go function in the test.
package scripttest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	addressFile = ".scripttest-address"
	answersFile = ".scripttest-answers"
)

// Call is one invocation of a fake command.
type Call struct {
	Tool  string
	Args  []string
	Stdin string
	Env   []string
	Dir   string
	Files map[string]string // what the script substituted for a file, by path
}

func (c Call) String() string { return c.Tool + " " + strings.Join(c.Args, " ") }

// Has reports whether every word or phrase appears in the arguments.
func (c Call) Has(phrases ...string) bool {
	line := " " + strings.Join(c.Args, " ") + " "
	for _, phrase := range phrases {
		if !strings.Contains(line, " "+phrase+" ") {
			return false
		}
	}
	return true
}

// Flag returns the value of --name=value or --name value.
func (c Call) Flag(name string) string {
	for i, arg := range c.Args {
		if value, found := strings.CutPrefix(arg, name+"="); found {
			return value
		}
		if arg == name && i+1 < len(c.Args) {
			return c.Args[i+1]
		}
	}
	return ""
}

// Operands returns the arguments that are neither flags nor the values of the given flags.
func (c Call) Operands(valued ...string) []string {
	var words []string
	for i := 0; i < len(c.Args); i++ {
		switch {
		case slices.Contains(valued, c.Args[i]):
			i++
		case !strings.HasPrefix(c.Args[i], "-"):
			words = append(words, c.Args[i])
		}
	}
	return words
}

func (c Call) Getenv(name string) string {
	for _, entry := range slices.Backward(c.Env) {
		if value, found := strings.CutPrefix(entry, name+"="); found {
			return value
		}
	}
	return ""
}

type Reply struct {
	Stdout, Stderr string
	Exit           int
	After          <-chan struct{} `json:"-"` // the command ends only after this closes, while others run
}

func Out(text string) Reply { return Reply{Stdout: text} }

func Fail(message string) Reply { return Reply{Stderr: message + "\n", Exit: 1} }

// Script describes one run. Commands named in Tools never reach the real tool of that name.
type Script struct {
	Path  string
	Args  []string
	Env   map[string]string
	Dir   string
	Stdin string
	Tools map[string]func(Call) Reply
}

type Result struct {
	Stdout, Stderr string
	Exit           int
	Calls          []Call
}

func (r Result) Output() string { return r.Stdout + r.Stderr }

// Matching returns the calls whose command line contains every fragment.
func (r Result) Matching(fragments ...string) []Call {
	var found []Call
	for _, call := range r.Calls {
		if !slices.ContainsFunc(fragments, func(fragment string) bool { return !strings.Contains(call.String(), fragment) }) {
			found = append(found, call)
		}
	}
	return found
}

// Index returns the position of the first matching call, or -1.
func (r Result) Index(fragments ...string) int {
	return slices.IndexFunc(r.Calls, func(call Call) bool {
		return !slices.ContainsFunc(fragments, func(fragment string) bool { return !strings.Contains(call.String(), fragment) })
	})
}

func (r Result) Succeeded(t testing.TB) Result {
	t.Helper()
	if r.Exit != 0 {
		t.Fatalf("exit %d\n%s\ncalls:\n%s", r.Exit, r.Output(), r.transcript())
	}
	return r
}

// Refused requires a failing exit and every reason in the output.
func (r Result) Refused(t testing.TB, reasons ...string) Result {
	t.Helper()
	if r.Exit == 0 {
		t.Fatalf("succeeded, want a refusal\n%s\ncalls:\n%s", r.Output(), r.transcript())
	}
	for _, reason := range reasons {
		if !strings.Contains(r.Output(), reason) {
			t.Errorf("exit %d without %q:\n%s", r.Exit, reason, r.Output())
		}
	}
	return r
}

// Never fails when any call matches.
func (r Result) Never(t testing.TB, fragments ...string) {
	t.Helper()
	for _, call := range r.Matching(fragments...) {
		t.Errorf("unexpected call: %s", call)
	}
}

// Ordered requires each fragment to match a call after the one before it.
func (r Result) Ordered(t testing.TB, fragments ...string) {
	t.Helper()
	next := 0
	for _, fragment := range fragments {
		at := slices.IndexFunc(r.Calls[next:], func(call Call) bool { return strings.Contains(call.String(), fragment) })
		if at < 0 {
			t.Fatalf("no call matches %q after call %d\n%s", fragment, next, r.transcript())
		}
		next += at + 1
	}
}

func (r Result) transcript() string {
	var lines strings.Builder
	for _, call := range r.Calls {
		lines.WriteString(call.String() + "\n")
	}
	return lines.String()
}

// Path resolves a file of this repository.
func Path(elements ...string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(append([]string{filepath.Dir(file), "../../../.."}, elements...)...)
}

// Run executes the script with an environment that holds only PATH, HOME, TMPDIR and the given variables.
func (s Script) Run(t testing.TB) Result {
	t.Helper()
	bin := t.TempDir()
	home := t.TempDir()
	calls := serve(t, bin, s.Tools)
	path := s.Path
	if !filepath.IsAbs(path) {
		path = Path(path)
	}
	command := exec.CommandContext(t.Context(), path, s.Args...)
	for suffix, interpreter := range map[string]string{".sh": "bash", ".mjs": "node"} {
		if strings.HasSuffix(path, suffix) {
			command = exec.CommandContext(t.Context(), interpreter, append([]string{path}, s.Args...)...)
		}
	}
	command.Dir = s.Dir
	if command.Dir == "" {
		command.Dir = Path()
	}
	environment := map[string]string{"PATH": bin + ":" + os.Getenv("PATH"), "HOME": home, "TMPDIR": home, "LC_ALL": "C"}
	for name, value := range s.Env {
		if name == "PATH" {
			value = bin + ":" + value
		}
		environment[name] = value
	}
	for name, value := range environment {
		command.Env = append(command.Env, name+"="+value)
	}
	answers := filepath.Join(bin, answersFile)
	if err := os.WriteFile(answers, []byte(s.Stdin), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(answers)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return Result{Stdout: stdout.String(), Stderr: stderr.String(), Exit: command.ProcessState.ExitCode(), Calls: calls()}
}

// relayBinary is built without the race detector and kept in the Go build cache, so a fake command starts as fast as a real small one.
var relayBinary = sync.OnceValues(func() (string, error) {
	command := exec.Command("go", "-C", Path("scripts/go"), "tool", "-n", "relay")
	command.Stderr = os.Stderr
	out, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("build the relay: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
})

func serve(t testing.TB, bin string, tools map[string]func(Call) Reply) func() []Call {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	executable, err := relayBinary()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, addressFile), []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for tool := range tools {
		if err := os.Symlink(executable, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var calls []Call
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer connection.Close()
				var call Call
				// Read to the end: Linux drops the answer when a connection closes with unread input.
				sent, err := io.ReadAll(connection)
				if err != nil || json.Unmarshal(sent, &call) != nil {
					return
				}
				mu.Lock()
				calls = append(calls, call)
				reply := tools[call.Tool](call)
				mu.Unlock()
				if reply.After != nil {
					select {
					case <-reply.After:
					case <-time.After(20 * time.Second):
						reply = Fail(call.Tool + " waited too long")
					}
				}
				_ = json.NewEncoder(connection).Encode(reply)
			}()
		}
	}()
	return func() []Call {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// Relay is the whole of a fake command. It drains stdin, as a real remote command does, then asks the test for its reply.
// It leaves the script's own stdin alone, because that holds the operator's answers to later questions.
func Relay() int {
	command, err := exec.LookPath(os.Args[0])
	if err != nil {
		return 126
	}
	address, err := os.ReadFile(filepath.Join(filepath.Dir(command), addressFile))
	if err != nil {
		return 126
	}
	return relay(command, string(address))
}

func relay(command, address string) int {
	var stdin []byte
	own, ownErr := os.Stat(filepath.Join(filepath.Dir(command), answersFile))
	inherited, inheritedErr := os.Stdin.Stat()
	if ownErr != nil || inheritedErr != nil || !os.SameFile(own, inherited) {
		var err error
		if stdin, err = io.ReadAll(os.Stdin); err != nil {
			return 125
		}
	}
	connection, err := net.Dial("tcp", address)
	if err != nil {
		return 125
	}
	defer connection.Close()
	directory, _ := os.Getwd()
	call := Call{Tool: filepath.Base(os.Args[0]), Args: os.Args[1:], Stdin: string(stdin), Env: os.Environ(), Dir: directory, Files: map[string]string{}}
	for _, arg := range call.Args {
		if at := strings.Index(arg, "/dev/fd/"); at >= 0 {
			content, err := os.ReadFile(arg[at:])
			if err != nil {
				return 125
			}
			call.Files[arg[at:]] = string(content)
		}
	}
	var reply Reply
	if json.NewEncoder(connection).Encode(call) != nil || connection.(*net.TCPConn).CloseWrite() != nil || json.NewDecoder(connection).Decode(&reply) != nil {
		return 125
	}
	_, _ = io.WriteString(os.Stdout, reply.Stdout)
	_, _ = io.WriteString(os.Stderr, reply.Stderr)
	return reply.Exit
}
