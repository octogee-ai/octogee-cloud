package giteabrokerprobe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/jstext"
)

type BrokerClient interface {
	AssignedUsers(ctx context.Context, completeOnly bool) ([]fleetbroker.AssignedUserSnapshot, error)
}

type Options struct {
	LookupEnv    func(string) string
	HTTPClient   *http.Client
	CreateClient func(gatewayID string) BrokerClient
	RepoExists   func(ctx context.Context, owner, repo string) (bool, error)
}

type Result struct {
	Slug                string
	WorkspaceRepoExists bool
}

func required(lookup func(string) string, name string) (string, error) {
	v := strings.TrimSpace(lookup(name))
	if v == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	return v, nil
}

func giteaBrokerBaseURL(lookup func(string) string) string {
	if v := lookup("GITEA_ADMIN_BROKER_URL"); v != "" {
		return v
	}
	if v := lookup("GATEWAY_EDGE_INTERNAL_URL"); v != "" {
		return v
	}
	return "http://127.0.0.1:3001"
}

func encodeURIComponent(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func defaultRepoExists(ctx context.Context, lookup func(string) string, httpClient *http.Client, owner, repo string) (bool, error) {
	routePath := "/internal/gitea/repo-exists?org=" + encodeURIComponent(owner) + "&repo=" + encodeURIComponent(repo)
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodGet,
		URL:        giteaBrokerBaseURL(lookup) + routePath,
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		snippet := jstext.Truncate(string(raw), 300)
		return false, fmt.Errorf("gitea-broker GET %s → %d %s", routePath, resp.StatusCode, snippet)
	}

	var doc struct {
		Exists bool `json:"exists"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return false, err
	}
	return doc.Exists, nil
}

func Probe(ctx context.Context, opts Options) (Result, error) {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	if strings.TrimSpace(lookup("GIT_API_TOKEN")) != "" {
		return Result{}, errors.New("legacy GIT_API_TOKEN must not be present in the gateway container")
	}
	if _, err := required(lookup, "GITEA_ADMIN_BROKER_URL"); err != nil {
		return Result{}, err
	}
	gatewayID, err := required(lookup, "GATEWAY_ID")
	if err != nil {
		return Result{}, err
	}

	var client BrokerClient
	if opts.CreateClient != nil {
		client = opts.CreateClient(gatewayID)
	} else {
		client = fleetbroker.NewClient(gatewayID, "", fleetbroker.ClientOptions{
			LookupEnv:  lookup,
			HTTPClient: opts.HTTPClient,
		})
	}

	users, err := client.AssignedUsers(ctx, false)
	if err != nil {
		return Result{}, err
	}
	var slug string
	for _, user := range users {
		if strings.TrimSpace(user.Slug) != "" {
			slug = user.Slug
			break
		}
	}
	if slug == "" {
		return Result{}, fmt.Errorf("gateway %s has no assigned tenant for the Gitea broker probe", gatewayID)
	}

	repoExistsFn := opts.RepoExists
	if repoExistsFn == nil {
		repoExistsFn = func(c context.Context, owner, repo string) (bool, error) {
			return defaultRepoExists(c, lookup, opts.HTTPClient, owner, repo)
		}
	}
	exists, err := repoExistsFn(ctx, slug, "workspace")
	if err != nil {
		return Result{}, err
	}
	return Result{Slug: slug, WorkspaceRepoExists: exists}, nil
}

func RunWithIO(ctx context.Context, opts Options, stdout, stderr io.Writer) int {
	res, err := Probe(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "[gitea-broker-probe] %s\n", err.Error())
		return 1
	}
	state := "absent"
	if res.WorkspaceRepoExists {
		state = "present"
	}
	_, _ = fmt.Fprintf(stdout, "Gitea broker read succeeded for %s; workspace repo %s\n", res.Slug, state)
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), Options{}, os.Stdout, os.Stderr)
}
