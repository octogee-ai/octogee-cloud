package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode"
)

const (
	initOutputLines = 5
	initOutputMax   = 500
)

var digitsRe = regexp.MustCompile(`[0-9]+`)

type initExitError struct {
	name   string
	code   int
	output string
}

func (e *initExitError) Error() string {
	if e.output == "" {
		return fmt.Sprintf("init container %s exited %d", e.name, e.code)
	}
	return fmt.Sprintf("init container %s exited %d: %s", e.name, e.code, e.output)
}

// initOutput returns the last lines of a failed init container without the
// credentials the container was given.
func initOutput(ctx context.Context, engine DockerEngine, spec DockerContainerSpec) (string, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/"+encodeURIComponent(spec.Name)+"/logs?stdout=1&stderr=1&tail=20", nil, nil)
	if err != nil {
		return "", err
	}
	if err := assertDockerOK(resp, "logs "+spec.Name); err != nil {
		return "", err
	}
	stdout, text := demuxDockerStream(resp.Raw)
	if strings.TrimSpace(text) == "" {
		text = stdout
	}
	text = StripVTControlCharacters(text)
	if spec.Config.Env != nil {
		for _, entry := range *spec.Config.Env {
			name, value, _ := strings.Cut(entry, "=")
			if value != "" && (isCredentialField(name) || strings.HasSuffix(name, "_DSN")) {
				text = strings.ReplaceAll(text, value, redactedValue)
			}
		}
	}
	text = RedactSecrets(RedactSecrets(text, true), false)
	var lines []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line))
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lastText(strings.Join(lines[max(0, len(lines)-initOutputLines):], " | "), initOutputMax), nil
}

// recordInitResult counts how often the init container of this rendered bundle
// has failed in a row with the same exit code and output, apart from numbers in
// the output such as times and process IDs. Any other result starts over.
func (d *VmAgentDeps) recordInitResult(bundle *GatewayVmRuntimeBundle, err error) {
	var exit *initExitError
	if !errors.As(err, &exit) {
		d.initFailure.Store(nil)
		return
	}
	failure := &GatewayVmInitFailure{BundleVersion: bundle.Version, RenderedAt: bundle.RenderedAt, Failures: 1, Error: exit.Error(),
		cause: fmt.Sprintf("%s %d %s", exit.name, exit.code, digitsRe.ReplaceAllString(exit.output, ""))}
	if last := d.initFailure.Load(); last != nil && last.BundleVersion == failure.BundleVersion && last.RenderedAt == failure.RenderedAt && last.cause == failure.cause {
		failure.Failures = last.Failures + 1
	}
	d.initFailure.Store(failure)
}
