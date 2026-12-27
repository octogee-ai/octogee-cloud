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
	if cfg.ValidateCredentials(time.Now()) != nil {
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
	return commandResult(ctx, args, out.buf.Bytes(), err)
}

// A complete successful create response is identity evidence even if
// cancellation wins just after Wait. Never trust a failed process's output.
func commandResult(ctx context.Context, args []string, raw []byte, err error) ([]byte, error) {
	if cause := ctx.Err(); cause != nil {
		if err == nil && len(args) >= 2 && args[0] == "workspace" && args[1] == "create" {
			return raw, cause
		}
		return nil, cause
	}
	if err != nil {
		return nil, errCLI
	}
	return raw, nil
}
