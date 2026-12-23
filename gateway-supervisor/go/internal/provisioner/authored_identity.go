package provisioner

import (
	"errors"
	"os"
	"regexp"
	"strings"
)

const identityFile = "IDENTITY.md"

var identityNameLineRe = regexp.MustCompile("(?im)^[ \\t]*-[ \\t*_`]*name[ \\t*_`]*:.*\n?")

func readWorkspaceIdentity(dir *os.Root) (string, bool, error) {
	content, found, err := readConfinedRegularUTF8(dir, identityFile)
	if errors.Is(err, errUnsafeContextFileTarget) {
		return "", false, nil
	}
	return content, found, err
}

func registeredIdentity(content, agentID string) bool {
	names := identityNameLineRe.FindAllString(content, -1)
	return len(names) == 1 && strings.TrimSuffix(names[0], "\n") == "- Name: "+agentID
}

func identityWithoutName(content string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	return strings.TrimRight(identityNameLineRe.ReplaceAllString(content, ""), "\n")
}

// OpenClaw's agents.create replaces the Name line of IDENTITY.md with the agent
// ID. Undo that only when nothing else in the file differs from the authored one.
func restoreAuthoredIdentity(dir *os.Root, agentID, authored string) error {
	content, found, err := readWorkspaceIdentity(dir)
	if err != nil || !found {
		return err
	}
	if content == authored || !registeredIdentity(content, agentID) || identityWithoutName(content) != identityWithoutName(authored) {
		return nil
	}
	return writeConfinedRegularAtomic(dir, identityFile, []byte(authored))
}

// Repair what a registration that never returned left on an unmounted target.
func undoRegistration(workspace, agentID string, identityOK func() bool, current func() error, committed func() (string, error)) error {
	dir, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer dir.Close()
	content, found, err := readWorkspaceIdentity(dir)
	if err != nil || !found || !registeredIdentity(content, agentID) || !identityOK() {
		return err
	}
	authored, err := committed()
	if err != nil {
		return nil
	}
	if err := current(); err != nil {
		return err
	}
	return restoreAuthoredIdentity(dir, agentID, authored)
}
