package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

type DesktopControlError struct {
	Status  int
	Message string
}

func (e *DesktopControlError) Error() string {
	return e.Message
}

type DesktopControl struct {
	Tools    func(ctx context.Context) (*DesktopToolsStatus, error)
	Recovery func(ctx context.Context) (GatewayVmBootRecoverySample, error)
	Run      func(ctx context.Context, action string) error
}

type DesktopToolsStatus struct {
	Rebuildable bool `json:"rebuildable"`
}

func DesktopActionTimeout(action string) time.Duration {
	if action == "start" {
		return 23 * time.Minute
	}
	if action == "reconcile-tools" {
		return 21 * time.Minute
	}
	return 60 * time.Second
}

func runDesktopAction(ctx context.Context, client *http.Client, action string) ([]byte, error) {
	timeout := DesktopActionTimeout(action)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://unix/"+action, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("desktop %s timed out", action)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("desktop %s timed out", action)
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		tail := lastText(string(body), 500)
		return nil, &DesktopControlError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("desktop %s: HTTP %d: %s", action, resp.StatusCode, tail),
		}
	}
	return body, nil
}

func createDesktopControlWithClient(client *http.Client) DesktopControl {
	return DesktopControl{
		Run: func(ctx context.Context, action string) error {
			_, err := runDesktopAction(ctx, client, action)
			return err
		},
		Tools: func(ctx context.Context) (*DesktopToolsStatus, error) {
			raw, err := runDesktopAction(ctx, client, "record-tools")
			if err != nil {
				return nil, err
			}
			var parsed map[string]any
			if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
				return nil, errors.New("native tool rebuild status is malformed")
			}
			rebuildable, ok := parsed["rebuildable"].(bool)
			if !ok {
				return nil, errors.New("native tool rebuild status is malformed")
			}
			return &DesktopToolsStatus{Rebuildable: rebuildable}, nil
		},
		Recovery: func(ctx context.Context) (GatewayVmBootRecoverySample, error) {
			raw, err := runDesktopAction(ctx, client, "accept-home-recovery")
			if err != nil {
				return GatewayVmBootRecoverySample{}, err
			}
			var sample GatewayVmBootRecoverySample
			if err := json.Unmarshal(raw, &sample); err != nil {
				return GatewayVmBootRecoverySample{}, errors.New("native home recovery status is malformed")
			}
			if !IsGatewayVmBootRecoverySample(&sample) {
				return GatewayVmBootRecoverySample{}, errors.New("native home recovery status is malformed")
			}
			return sample, nil
		},
	}
}

func CreateDesktopControl(socketPaths ...string) DesktopControl {
	socketPath := "/run/octogee-desktop/control.sock"
	if len(socketPaths) > 0 && socketPaths[0] != "" {
		socketPath = socketPaths[0]
	}
	client := &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", socketPath)
			},
		},
	}
	return createDesktopControlWithClient(client)
}
