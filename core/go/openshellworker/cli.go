package openshellworker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

type output struct{ buf bytes.Buffer }

func (o *output) Write(p []byte) (int, error) {
	if len(p) > 1<<20-o.buf.Len() {
		return 0, errCLI
	}
	return o.buf.Write(p)
}

// Never expose raw CLI output, environment or process errors to callers.
func (c *Client) command(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg := c.config
	cmd := exec.CommandContext(ctx, cfg.Binary, append([]string{"--gateway", cfg.Gateway, "--gateway-endpoint", cfg.Endpoint}, args...)...)
	cmd.Env = []string{"HOME=/nonexistent", "XDG_CONFIG_HOME=" + cfg.ClientTLSDir}
	if err := isolateCommand(cmd); err != nil {
		return nil, errCLI
	}
	// Own stdout so Wait returns when the leader exits. Otherwise os/exec
	// waits for inherited pipes and a helper can mutate during WaitDelay.
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, errCLI
	}
	defer reader.Close()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		return nil, errCLI
	}
	var out output
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(&out, reader)
		if err != nil {
			reader.Close()
		}
		copied <- err
	}()
	waitErr := cmd.Wait()
	// An isolated group should now be empty. Any surviving process, even
	// after apparent success, makes the remote result ambiguous.
	groupErr := cmd.Cancel()
	select {
	case err := <-copied:
		if err != nil || waitErr != nil || !errors.Is(groupErr, os.ErrProcessDone) {
			return nil, errCLI
		}
	case <-time.After(time.Second):
		return nil, errCLI
	}
	return out.buf.Bytes(), nil
}
