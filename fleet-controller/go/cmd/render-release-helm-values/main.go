package main

import (
	"context"
	"fmt"
	"os"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/controller"
	"golang.org/x/oauth2/google"
)

type applicationCredentials struct{}

func (applicationCredentials) AccessToken(ctx context.Context) (string, error) {
	source, err := google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return "", err
	}
	token, err := source.Token()
	if err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: render-release-helm-values <full-source-sha>")
		os.Exit(1)
	}
	values, err := controller.RenderReleaseHelmValues(context.Background(), os.Getenv("OCTOGEE_DEPLOYMENT_TARGETS"), os.Args[1], applicationCredentials{})
	if err == nil {
		_, err = os.Stdout.Write(values)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
