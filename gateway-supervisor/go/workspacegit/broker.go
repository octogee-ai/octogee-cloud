package workspacegit

import (
	"context"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
)

func lookup(key string) string {
	if key == "GITEA_ADMIN_BROKER_URL" {
		for _, name := range []string{key, "OCTOGEE_API_URL", "FLEET_BROKER_URL"} {
			if value := strings.TrimRight(strings.TrimSpace(os.Getenv(name)), "/"); value != "" {
				return value
			}
		}
	}
	if key == "GIT_API_URL" && os.Getenv(key) == "" {
		namespace := strings.TrimSpace(os.Getenv("CONTROL_PLANE_NAMESPACE"))
		if namespace == "" {
			namespace = strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
		}
		if namespace == "" {
			namespace = "octogee"
		}
		return "http://octogee-gitea-http." + namespace + ".svc.cluster.local:3000"
	}
	return os.Getenv(key)
}

var githubSource = regexp.MustCompile(`^github:([A-Za-z0-9][A-Za-z0-9._-]{0,62})/([A-Za-z0-9][A-Za-z0-9._-]{0,62})$`)

func Remote(slug, repo string) (string, error) {
	if match := githubSource.FindStringSubmatch(repo); match != nil {
		return "https://github.com/" + match[1] + "/" + match[2] + ".git", nil
	}
	return giteabroker.GiteaHTTPRemoteURL(lookup, slug, repo)
}

var broker = giteabroker.NewClient(giteabroker.ClientOptions{
	LookupEnv:  lookup,
	HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
})

func RequestEnvironment(ctx context.Context, slug, repo string, write bool) ([]string, error) {
	denied := errors.New("workspace Git access unavailable")
	origin, err := giteabroker.GiteaHTTPOrigin(lookup)
	if err != nil || lookup("GITEA_ADMIN_BROKER_URL") == "" {
		return nil, denied
	}
	remote, err := Remote(slug, repo)
	if err != nil {
		return nil, denied
	}
	issued, err := broker.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{RequireWrite: write})
	if err != nil || issued == nil || issued.RemoteBaseURL != origin || issued.ExpiresAt <= float64(time.Now().UnixMilli()+5000) || (write && giteabroker.IsReadOnlyGiteaHTTPToken(issued)) {
		broker.ClearCachedHTTPToken(slug)
		return nil, denied
	}
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + remote + ".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: " + issued.AuthorizationHeader}, nil
}
