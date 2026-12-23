package openshellworker

import (
	"testing"
	"time"
)

func TestUnsetCredentialCallback(t *testing.T) {
	var check func(time.Time) error
	c := Client{config: Config{CredentialCheck: &check}}
	if _, err := c.command(t.Context(), "whoami"); err != errCLI {
		t.Fatal(err)
	}
}
