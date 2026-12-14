package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

const logEntriesURL = "https://logging.googleapis.com/v2/entries:list"

type cloudLogs struct {
	resource string
	tokens   compute.TokenProvider
	client   *http.Client
}

// The cluster project comes from the same namespace-checked deployment target
// as the TS controller. Neither the caller nor the artifact or compute project
// chooses which project's logs are read.
func newCloudLogs(target deploymentTarget) adminapi.LogEntriesSource {
	if (target.Environment != "test" && target.Environment != "prod") || !registryPart.MatchString(target.ClusterProjectID) {
		return nil
	}
	return &cloudLogs{
		resource: "projects/" + target.ClusterProjectID,
		tokens:   &compute.MetadataTokenProvider{},
		client:   &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (s *cloudLogs) List(ctx context.Context, filter, orderBy string, pageSize int, pageToken string) ([]any, string, error) {
	query := map[string]any{"resourceNames": []string{s.resource}, "filter": filter, "orderBy": orderBy, "pageSize": pageSize}
	if pageToken != "" {
		query["pageToken"] = pageToken
	}
	body, err := json.Marshal(query)
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, logEntriesURL, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	token, err := s.tokens.AccessToken(ctx)
	if err != nil || token == "" {
		return nil, "", errors.New("logging identity unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", errors.New("logging request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("logging request returned HTTP %d", resp.StatusCode)
	}
	var page struct {
		Entries []any  `json:"entries"`
		Next    string `json:"nextPageToken"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&page); err != nil {
		return nil, "", errors.New("invalid logging response")
	}
	return page.Entries, page.Next, nil
}
