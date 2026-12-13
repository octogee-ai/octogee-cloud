package provisioner

import (
	"context"
	"encoding/json"
	"io"
	"net/rpc"
	"net/rpc/jsonrpc"
	"os/exec"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type subscriptionInput struct {
	AgentIDs     []string                             `json:"agentIds,omitempty"`
	Credentials  []fleetbroker.SubscriptionCredential `json:"credentials"`
	Disconnected []string                             `json:"disconnected"`
	Action       string                               `json:"action"`
	AgentID      string                               `json:"agentId,omitempty"`
	FlowID       string                               `json:"flowId,omitempty"`
	Code         string                               `json:"code,omitempty"`
}
type subscriptionCall func(context.Context, string, subscriptionInput) (json.RawMessage, error)

type subscriptionWorker struct {
	ctx    context.Context
	dir    string
	runner string
	mu     sync.Mutex
	client *rpc.Client
}

type subscriptionPipes struct {
	io.ReadCloser
	io.WriteCloser
}

func (p subscriptionPipes) Close() error {
	_ = p.WriteCloser.Close()
	return p.ReadCloser.Close()
}

func (w *subscriptionWorker) connect() (*rpc.Client, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.client != nil {
		return w.client, nil
	}
	cmd := exec.CommandContext(w.ctx, "node", w.runner, w.dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		_ = out.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	client := jsonrpc.NewClient(subscriptionPipes{out, in})
	w.client = client
	go func() {
		_ = cmd.Wait()
		w.mu.Lock()
		if w.client == client {
			w.client = nil
		}
		w.mu.Unlock()
		_ = client.Close()
	}()
	return client, nil
}

func (w *subscriptionWorker) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.client != nil {
		_ = w.client.Close()
		w.client = nil
	}
}

func (w *subscriptionWorker) call(ctx context.Context, provider string, in subscriptionInput) (json.RawMessage, error) {
	client, err := w.connect()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 65*time.Second)
	defer cancel()
	var result struct {
		Value json.RawMessage `json:"value"`
	}
	task := client.Go(provider, in, &result, nil)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case done := <-task.Done:
		return result.Value, done.Error
	}
}
