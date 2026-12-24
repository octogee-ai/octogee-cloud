package deskcontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
)

const (
	OctoDeskUsage         = `usage: octo-desk note "<text>"`
	OctoDesktopStyleUsage = "usage: octo-desktop-style familiar|omarchy"
	DefaultEdgeURL        = "http://127.0.0.1:3001"
	DefaultTokenPath      = "/var/run/secrets/octogee-gateway-broker/token"
	noteMax               = 500
	requestTimeout        = 150 * time.Second
)

type DeskCommand struct {
	Path string
	Body map[string]string
}

type Options struct {
	LookupEnv  func(string) string
	ReadFile   func(string) ([]byte, error)
	HTTPClient *http.Client
	Stdout     io.Writer
	Stderr     io.Writer
}

func ParseOctoDeskArgs(args []string) (DeskCommand, error) {
	note := ""
	if len(args) == 2 && args[0] == "note" {
		note = strings.TrimSpace(args[1])
	}
	if note == "" || len(utf16.Encode([]rune(note))) > noteMax {
		return DeskCommand{}, errors.New(OctoDeskUsage)
	}
	return DeskCommand{
		Path: "/desk/note",
		Body: map[string]string{"note": note},
	}, nil
}

func ParseOctoDesktopStyleArgs(args []string) (DeskCommand, error) {
	style := ""
	if len(args) == 1 {
		style = args[0]
	}
	if style != "familiar" && style != "omarchy" {
		return DeskCommand{}, errors.New(OctoDesktopStyleUsage)
	}
	return DeskCommand{
		Path: "/style",
		Body: map[string]string{"style": style},
	}, nil
}

func parseAnswer(text string) map[string]any {
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err == nil {
		if m, ok := parsed.(map[string]any); ok && m != nil {
			return m
		}
	}
	snippet := jstext.Truncate(text, 200)
	return map[string]any{"error": snippet}
}

var defaultHTTPClient = &http.Client{Timeout: requestTimeout}

func RunDeskCLI(ctx context.Context, name string, args []string, opts Options) int {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	readFile := opts.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = defaultHTTPClient
	}

	var cmd DeskCommand
	var parseErr error
	switch name {
	case "octo-desk":
		cmd, parseErr = ParseOctoDeskArgs(args)
	case "octo-desktop-style":
		cmd, parseErr = ParseOctoDesktopStyleArgs(args)
	default:
		parseErr = fmt.Errorf("unknown desk command: %s", name)
	}
	if parseErr != nil {
		_, _ = fmt.Fprintln(stderr, parseErr.Error())
		return 2
	}

	edge := strings.TrimSpace(lookup("GATEWAY_EDGE_INTERNAL_URL"))
	if edge == "" {
		edge = DefaultEdgeURL
	}
	edge = strings.TrimRight(edge, "/")

	tokenPath := strings.TrimSpace(lookup("OCTOGEE_API_SA_TOKEN_PATH"))
	if tokenPath == "" {
		tokenPath = DefaultTokenPath
	}

	rawToken, err := readFile(tokenPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s could not read this gateway's credential at %s: %s\n", name, tokenPath, err.Error())
		return 1
	}
	token := strings.TrimSpace(string(rawToken))

	payload, err := json.Marshal(cmd.Body)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, edge+"/internal/computer"+cmd.Path, bytes.NewReader(payload))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s could not reach this gateway's edge at %s: %s\n", name, edge, err.Error())
		return 1
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-k8s-sa-token", token)

	resp, err := httpClient.Do(req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s could not reach this gateway's edge at %s: %s\n", name, edge, err.Error())
		return 1
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	answer := parseAnswer(string(bodyBytes))

	if resp.StatusCode == http.StatusNotFound && answer["error"] == "computer_unavailable" {
		_, _ = fmt.Fprintln(stderr, "This workspace has no VM, so there is no Desk to change.")
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errMsg := "unexpected answer"
		if v, ok := answer["error"]; ok && v != nil {
			errMsg = fmt.Sprint(v)
		}
		_, _ = fmt.Fprintf(stderr, "%s failed (HTTP %d): %s\n", name, resp.StatusCode, errMsg)
		return 1
	}

	if cmd.Path == "/style" {
		_, _ = fmt.Fprintf(stdout, "Desktop style set to %v.\n", answer["style"])
	} else {
		_, _ = fmt.Fprintln(stdout, "Desk note updated.")
	}
	return 0
}

func RunOctoDesk(args []string) int {
	return RunDeskCLI(context.Background(), "octo-desk", args, Options{})
}

func RunOctoDesktopStyle(args []string) int {
	return RunDeskCLI(context.Background(), "octo-desktop-style", args, Options{})
}
