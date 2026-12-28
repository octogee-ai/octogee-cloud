// Command deployment-target prints one install of the deployment target registry
// for scripts and release automation.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/deploymenttarget"
)

func run(args []string, registryPath string, out io.Writer) error {
	if len(args) == 1 && args[0] == "--check" {
		return nil
	}
	helm := len(args) > 0 && args[0] == "--helm"
	if helm {
		args = args[1:]
	}
	var environment, id *string
	format, rejectCandidate := "github", false
	for _, arg := range args {
		_, value, _ := strings.Cut(arg, "=")
		switch {
		case strings.HasPrefix(arg, "--environment="):
			if environment != nil {
				return errors.New("--environment is given twice")
			}
			environment = &value
		case strings.HasPrefix(arg, "--target="):
			if id != nil {
				return errors.New("--target is given twice")
			}
			id = &value
		case strings.HasPrefix(arg, "--format=") && !helm:
			if value != "github" && value != "json" {
				return fmt.Errorf("Unknown output format: %s", value)
			}
			format = value
		case arg == "--reject-candidate-target" && !helm:
			rejectCandidate = true
		default:
			return fmt.Errorf("Unknown argument: %s", arg)
		}
	}
	if (environment == nil) == (id == nil) {
		return errors.New("Exactly one of --environment or --target is required")
	}
	registry, err := deploymenttarget.Load(registryPath)
	if err != nil {
		return err
	}
	var target *deploymenttarget.Target
	if environment != nil {
		target, err = registry.Active(*environment)
	} else {
		target, err = registry.Target(*id)
	}
	if err != nil {
		return err
	}
	if rejectCandidate && target.Lifecycle == "candidate" {
		return fmt.Errorf("Deployment target %s is a candidate and cannot be used for release or build automation", target.ID)
	}
	var text string
	if helm {
		text, err = target.HelmValues()
	} else {
		text, err = target.Output(format)
	}
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, text)
	return err
}

func main() {
	if err := run(os.Args[1:], strings.TrimSpace(os.Getenv(deploymenttarget.RegistryEnv)), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
