// Command operator-token prints a short-lived Admin API token signed with an operator key.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/k8sauth"
)

const usage = "Usage: operator-token <private-key.pem> [operator] [--audience <audience>]"

type request struct{ keyFile, subject, audience string }

func parse(args []string) (request, error) {
	parsed := request{audience: k8sauth.OperatorTokenAudienceFromEnvironment(nil)}
	var positional []string
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		switch {
		case name == "--audience":
			if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				value = args[i]
			}
			if parsed.audience = strings.TrimSpace(value); parsed.audience == "" {
				return request{}, errors.New("--audience requires a non-empty value\n" + usage)
			}
		case strings.HasPrefix(args[i], "-"):
			return request{}, fmt.Errorf("Unknown option: %s\n%s", args[i], usage)
		default:
			positional = append(positional, args[i])
		}
	}
	switch len(positional) {
	case 2:
		parsed.subject = positional[1]
	case 1:
		current, err := user.Current()
		if err != nil {
			return request{}, err
		}
		parsed.subject = current.Username
	default:
		return request{}, errors.New(usage)
	}
	parsed.keyFile = positional[0]
	return parsed, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	parsed, err := parse(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	key, err := os.ReadFile(parsed.keyFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	options := k8sauth.SignOperatorTokenOptions{PrivateKeyPEM: string(key), Subject: parsed.subject}
	if parsed.audience != "" {
		options.Audience = &parsed.audience
	}
	token, err := k8sauth.SignOperatorToken(options)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, token)
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
