package provisioner

import (
	"os"
	"regexp"
	"strings"
)

const identityFile = "IDENTITY.md"

var identityNameLineRe = regexp.MustCompile("(?im)^[ \\t]*-[ \\t*_`]*name[ \\t*_`]*:.*\n?")

func readWorkspaceIdentity(workspace string) (string, error) {
	dir, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	content, found, err := readConfinedRegularUTF8(dir, identityFile)
	if err == nil && !found {
		err = os.ErrNotExist
	}
	return content, err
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
func restoreAuthoredIdentity(workspace, agentID, authored string, current func() error) error {
	content, err := readWorkspaceIdentity(workspace)
	if err != nil || content == authored || !registeredIdentity(content, agentID) || identityWithoutName(content) != identityWithoutName(authored) {
		return nil
	}
	if err := current(); err != nil {
		return err
	}
	dir, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer dir.Close()
	return writeConfinedRegularAtomic(dir, identityFile, []byte(authored))
}
