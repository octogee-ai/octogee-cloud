// Command retire-legacy-alertmanager detaches the original managed Alertmanager selector from the active PROD cluster.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/internal/operator"
)

const usage = "Usage: retire-legacy-alertmanager [--apply]"

var (
	legacy   = map[string]any{"configSecret": map[string]any{"name": "alertmanager", "key": "alertmanager.yaml"}}
	policies = []string{"Octogee workload critical", "Octogee workload warning", "Octogee gateway runtime degraded"}
)

type operatorConfig struct {
	Metadata            struct{ ResourceVersion string }
	ManagedAlertmanager map[string]any
}

func command(program string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, program, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("%s failed during %s", program, args[0])
	}
	return out, nil
}

func read(target any, program string, args ...string) error {
	out, err := command(program, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, target); err != nil {
		return fmt.Errorf("%s returned unreadable output during %s", program, args[0])
	}
	return nil
}

func verifyRoutes(project string) error {
	var listed []struct {
		DisplayName          string
		Enabled              bool
		NotificationChannels []string
	}
	if err := read(&listed, "gcloud", "monitoring", "policies", "list", "--project="+project,
		"--format=json(displayName,enabled,notificationChannels)"); err != nil {
		return err
	}
	var channels []struct {
		Name, Type, VerificationStatus string
		Enabled                        bool
	}
	if err := read(&channels, "gcloud", "beta", "monitoring", "channels", "list", "--project="+project,
		"--format=json(name,type,enabled,verificationStatus)"); err != nil {
		return err
	}
	for _, name := range policies {
		enabled, matches := false, 0
		var routes []string
		for _, policy := range listed {
			if policy.DisplayName == name {
				matches++
				enabled, routes = policy.Enabled, policy.NotificationChannels
			}
		}
		if matches != 1 || !enabled {
			return errors.New("Expected one enabled policy for " + name)
		}
		for _, kind := range []string{"email", "sms", "pubsub"} {
			active := false
			for _, channel := range channels {
				verified := channel.VerificationStatus == "VERIFIED" || kind != "sms" && channel.VerificationStatus != "UNVERIFIED"
				active = active || channel.Type == kind && channel.Enabled && verified && slices.Contains(routes, channel.Name)
			}
			if !active {
				return fmt.Errorf("No active %s destination for %s", kind, name)
			}
		}
	}
	return nil
}

func retire(args []string) (string, error) {
	apply := len(args) == 1 && args[0] == "--apply"
	if len(args) > 0 && !apply {
		return "", errors.New(usage)
	}
	target, err := operator.SelectDeployment("prod")
	if err != nil {
		return "", err
	}
	if target.KubeContext == "" {
		return "", errors.New("An active PROD target is required")
	}
	resource := []string{"operatorconfig", "config", "-n", "gmp-public", "--context", target.KubeContext}
	current := func() (operatorConfig, error) {
		var config operatorConfig
		return config, read(&config, "kubectl", slices.Concat([]string{"get"}, resource, []string{"-o", "json"})...)
	}
	config, err := current()
	if err != nil {
		return "", err
	}
	if config.ManagedAlertmanager["configSecret"] == nil {
		return "No managed Alertmanager selector to remove.", nil
	}
	if !reflect.DeepEqual(config.ManagedAlertmanager, legacy) || config.Metadata.ResourceVersion == "" {
		return "", errors.New("Refusing to detach an unrecognized managed Alertmanager configuration")
	}
	if err := verifyRoutes(target.Project); err != nil {
		return "", err
	}
	logs, err := command("kubectl", "logs", "statefulset/alertmanager", "-n", "gke-gmp-system", "--context", target.KubeContext,
		"-c", "alertmanager", "--since=1h", "--tail=500")
	if err != nil {
		return "", err
	}
	// The selector alone cannot distinguish the placeholder from a configured receiver.
	if !slices.ContainsFunc(strings.Split(string(logs), "\n"), func(line string) bool {
		return strings.Contains(line, "discord-ops/discord") && strings.Contains(line, "discord.invalid")
	}) {
		return "", errors.New("No recent evidence of the legacy Discord placeholder")
	}
	if !apply {
		return "Dry run passed. Replacement policies and channels are enabled. Would detach the legacy selector.", nil
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/resourceVersion", "value": config.Metadata.ResourceVersion},
		{"op": "test", "path": "/managedAlertmanager", "value": legacy},
		{"op": "remove", "path": "/managedAlertmanager"},
	})
	if err != nil {
		return "", err
	}
	if _, err := command("kubectl", slices.Concat([]string{"patch"}, resource, []string{"--type=json", "-p", string(patch)})...); err != nil {
		return "", err
	}
	if config, err = current(); err != nil {
		return "", err
	}
	if config.ManagedAlertmanager["configSecret"] != nil {
		return "", errors.New("Selector still present after patch")
	}
	return "Legacy Alertmanager selector detached. The Secret is unchanged.", nil
}

func main() {
	message, err := retire(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(message)
}
