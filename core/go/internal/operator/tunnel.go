package operator

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	relayPort       = 15432
	relayAnnotation = "octogee.com/desktop-publication-runtime"
	stateSecret     = "platform-state-postgres"
	forwardLimit    = 30 * time.Second
	cleanupLimit    = time.Minute
)

var (
	databaseHost = regexp.MustCompile(`^[a-zA-Z0-9.:-]+$`)
	forwarding   = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+) -> 15432`)
)

type databaseSettings struct {
	image, host, port, name, user, password, sslMode, serverIdentity, ca string
}

func (target Deployment) kubectl(ctx context.Context, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "kubectl", append([]string{"--context", target.KubeContext, "--namespace", target.Namespace}, args...)...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl %s: %w\n%s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (target Deployment) inspect(ctx context.Context) (databaseSettings, error) {
	var settings databaseSettings
	var deployment struct {
		Metadata struct{ Annotations map[string]string }
		Spec     struct {
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
	}
	raw, err := target.kubectl(ctx, "get", "deployment", "glm-controller", "-o", "json")
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(raw, &deployment); err != nil {
		return settings, fmt.Errorf("read the fleet controller deployment: %w", err)
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "glm-controller" {
			settings.image = container.Image
		}
	}
	if !strings.Contains(settings.image, "@sha256:") {
		return settings, errors.New("the fleet controller has no digest-addressed image")
	}
	if deployment.Metadata.Annotations[relayAnnotation] != "go" {
		return settings, errors.New("the deployed fleet controller has no database relay")
	}
	var secret struct{ Data map[string][]byte }
	if raw, err = target.kubectl(ctx, "get", "secret", stateSecret, "-o", "json"); err != nil {
		return settings, err
	}
	if err := json.Unmarshal(raw, &secret); err != nil {
		return settings, fmt.Errorf("the %s Secret is not readable", stateSecret)
	}
	for _, field := range []struct {
		key      string
		value    *string
		fallback *string
	}{
		{"host", &settings.host, nil},
		{"port", &settings.port, new("5432")},
		{"database", &settings.name, nil},
		{"runtime-user", &settings.user, nil},
		{"runtime-password", &settings.password, nil},
		{"sslmode", &settings.sslMode, nil},
		{"tls-server-identity", &settings.serverIdentity, new("")},
		{"ca-cert", &settings.ca, new("")},
	} {
		encoded, present := secret.Data[field.key]
		if !present && field.fallback != nil {
			*field.value = *field.fallback
			continue
		}
		if *field.value = strings.TrimSpace(string(encoded)); *field.value == "" {
			return settings, fmt.Errorf("the platform database secret has no %s", field.key)
		}
	}
	port, err := strconv.Atoi(settings.port)
	if err != nil || port < 1 || port > 65535 || !databaseHost.MatchString(settings.host) {
		return settings, errors.New("the platform database address is invalid")
	}
	if settings.sslMode != "require" && settings.sslMode != "verify-full" {
		return settings, fmt.Errorf("the platform database tunnel does not support SSL mode %s", settings.sslMode)
	}
	return settings, nil
}

func relayPod(image string) ([]byte, error) {
	key := func(name, field string, optional bool) map[string]any {
		return map[string]any{"name": name, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": stateSecret, "key": field, "optional": optional}}}
	}
	return json.Marshal(map[string]any{"spec": map[string]any{
		"automountServiceAccountToken": false,
		"activeDeadlineSeconds":        7200,
		"nodeSelector":                 map[string]string{"cloud.google.com/private-node": "true"},
		"containers": []any{map[string]any{
			"name": "tunnel", "image": image,
			"command": []string{"/usr/local/bin/octogee-fleet-controller", "desktop-postgres"},
			"env":     []any{key("PLATFORM_DB_HOST", "host", false), key("PLATFORM_DB_PORT", "port", true)},
			"ports":   []any{map[string]int{"containerPort": relayPort}},
		}},
	}})
}

// WithDatabase runs work with settings that reach the deployed database through a relay pod, and removes the pod afterwards.
func (target Deployment) WithDatabase(ctx context.Context, work func(context.Context, []string) error) (err error) {
	if target.KubeContext == "" || target.Namespace == "" {
		return errors.New("the deployment target names no Kubernetes cluster and namespace")
	}
	settings, err := target.inspect(ctx)
	if err != nil {
		return err
	}
	overrides, err := relayPod(settings.image)
	if err != nil {
		return err
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	pod := "platform-state-fleet-" + hex.EncodeToString(suffix)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
		defer cancel()
		if _, failure := target.kubectl(cleanup, "delete", "pod", pod, "--ignore-not-found", "--wait=false"); failure != nil {
			err = errors.Join(err, fmt.Errorf("remove the database tunnel: %w", failure))
		}
	}()
	for _, args := range [][]string{
		{"run", pod, "--image=" + settings.image, "--restart=Never", "--labels=app=platform-state-migrate", "--overrides=" + string(overrides)},
		{"wait", "--for=create", "pod/" + pod, "--timeout=60s"},
		{"wait", "--for=condition=Ready", "pod/" + pod, "--timeout=180s"},
	} {
		if _, err := target.kubectl(ctx, args...); err != nil {
			return err
		}
	}
	forward, port, err := target.forward(ctx, pod)
	if err != nil {
		return err
	}
	defer forward()
	identity := ""
	if settings.sslMode == "verify-full" {
		if identity = settings.serverIdentity; identity == "" {
			identity = settings.host
		}
	}
	return work(ctx, []string{
		"PLATFORM_DB_HOST=127.0.0.1",
		"PLATFORM_DB_PORT=" + port,
		"PLATFORM_DB_NAME=" + settings.name,
		"PLATFORM_DB_USER=" + settings.user,
		"PLATFORM_DB_PASSWORD=" + settings.password,
		"PLATFORM_DB_SSLMODE=" + settings.sslMode,
		"PLATFORM_DB_TLS_SERVER_IDENTITY=" + identity,
		"PLATFORM_DB_CA_CERT=" + settings.ca,
	})
}

// The forward runs until stop, so interrupted work can still finish with the database.
func (target Deployment) forward(ctx context.Context, pod string) (stop func(), port string, err error) {
	running, cancel := context.WithCancel(context.WithoutCancel(ctx))
	command := exec.CommandContext(running, "kubectl", "--context", target.KubeContext, "--namespace", target.Namespace,
		"port-forward", "--address="+net.IPv4(127, 0, 0, 1).String(), "pod/"+pod, fmt.Sprintf(":%d", relayPort))
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := command.StdoutPipe()
	if err != nil {
		cancel()
		return nil, "", err
	}
	command.Stderr = command.Stdout
	if err := command.Start(); err != nil {
		cancel()
		return nil, "", err
	}
	found, ended := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(ended)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			if match := forwarding.FindStringSubmatch(lines.Text()); match != nil {
				select {
				case found <- match[1]:
				default:
				}
			}
		}
		_ = command.Wait()
	}()
	stop = func() {
		cancel()
		<-ended
	}
	timer := time.NewTimer(forwardLimit)
	defer timer.Stop()
	select {
	case port = <-found:
		return stop, port, nil
	case <-ended:
		err = errors.New("the platform database port-forward exited")
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errors.New("the platform database port-forward did not start")
	}
	stop()
	return nil, "", err
}
