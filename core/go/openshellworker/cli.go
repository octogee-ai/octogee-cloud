package openshellworker

import (
	"bytes"
	"context"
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
	if cfg.ValidateCredentials != nil && cfg.ValidateCredentials(time.Now()) != nil {
		return nil, errCLI
	}
	argv := append([]string{"--gateway", cfg.Gateway, "--gateway-endpoint", cfg.Endpoint}, args...)
	cmd := isolatedCLI(ctx, cfg.Binary, argv)
	if cmd == nil {
		return nil, errCLI
	}
	cmd.Env = []string{"HOME=/nonexistent", "XDG_CONFIG_HOME=" + cfg.ClientTLSDir}
	var out output
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	err := runCLI(ctx, cmd)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errCLI
	}
	return out.buf.Bytes(), nil
}
