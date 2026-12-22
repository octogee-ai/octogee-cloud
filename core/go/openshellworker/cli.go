package openshellworker

import (
	"bytes"
	"context"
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
	cmd.WaitDelay = time.Second
	var out output
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return nil, errCLI
	}
	return out.buf.Bytes(), nil
}
