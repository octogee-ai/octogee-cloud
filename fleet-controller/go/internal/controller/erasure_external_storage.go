package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

func cleanupClient() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type cleanupGoogle struct {
	client *http.Client
	tokens compute.TokenProvider
}

func cleanupGoogleClient(env map[string]string, scope string) (cleanupGoogle, error) {
	client := cleanupClient()
	var tokens compute.TokenProvider = &compute.MetadataTokenProvider{}
	if file := env["GOOGLE_APPLICATION_CREDENTIALS"]; file != "" {
		service, err := compute.LoadServiceAccountTokenProviderFromFile(file, nil)
		if err != nil {
			return cleanupGoogle{}, err
		}
		service.Scopes = []string{"https://www.googleapis.com/auth/" + scope}
		tokens = service
	}
	return cleanupGoogle{client, tokens}, nil
}

func (g cleanupGoogle) request(ctx context.Context, method, endpoint string, body io.Reader, target any) error {
	token, err := g.tokens.AccessToken(ctx)
	if err != nil {
		return errors.New("cleanup service authentication unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if method == "DELETE" && resp.StatusCode == 404 {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("cleanup request failed with HTTP %d", resp.StatusCode)
	}
	if target != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(target)
	}
	return nil
}

var artifactIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var generationPattern = regexp.MustCompile(`^[1-9][0-9]*$`)

func cleanupPrefixes(c userCleanup, backend string) ([]string, error) {
	if !cleanupUID.MatchString(c.UID) || (c.Slug != "" && !cleanupSlug.MatchString(c.Slug)) {
		return nil, errors.New("invalid storage cleanup scope")
	}
	prefixes := []string{"agent-imports/" + c.UID + "/"}
	if c.Slug != "" {
		prefixes = append(prefixes, "customers/"+c.Slug+"/")
	}
	if backend == "gcs" {
		prefixes = append(prefixes, "avatars/"+c.UID+"/", "post-covers/"+c.UID+"/")
		for _, id := range c.Artifacts {
			if !artifactIDPattern.MatchString(id) {
				return nil, errors.New("invalid chat artifact scope")
			}
			prefixes = append(prefixes, "chat-artifacts/"+id+"/")
		}
	}
	return prefixes, nil
}

type gcsVersion struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
}

// List the complete prefix before changing it so pagination cannot skip a
// generation. A missing exact version is an idempotent retry.
func (g cleanupGoogle) gcsPrefix(ctx context.Context, bucket, prefix string, verify bool) error {
	if bucket == "" {
		return errors.New("missing BLOB_GCS_BUCKET")
	}
	base := "https://storage.googleapis.com/storage/v1/b/" + url.PathEscape(bucket) + "/o"
	query := url.Values{"prefix": {prefix}, "versions": {"true"}, "fields": {"items(name,generation),nextPageToken"}}
	seen := map[string]bool{}
	var targets []gcsVersion
	for {
		var page *struct {
			Items json.RawMessage `json:"items"`
			Next  json.RawMessage `json:"nextPageToken"`
		}
		if err := g.request(ctx, "GET", base+"?"+query.Encode(), nil, &page); err != nil {
			return err
		}
		if page == nil {
			return errors.New("invalid GCS listing")
		}
		if page.Items != nil {
			var items []gcsVersion
			if err := json.Unmarshal(page.Items, &items); err != nil || items == nil {
				return errors.New("invalid GCS items")
			}
			for _, item := range items {
				if !strings.HasPrefix(item.Name, prefix) || !generationPattern.MatchString(item.Generation) {
					return errors.New("invalid GCS cleanup target")
				}
				if verify {
					return errors.New("GCS versions remain after cleanup")
				}
				targets = append(targets, item)
			}
		}
		if page.Next == nil {
			break
		}
		var next string
		if err := json.Unmarshal(page.Next, &next); err != nil || next == "" || seen[next] {
			return errors.New("invalid GCS cleanup page token")
		}
		seen[next] = true
		query.Set("pageToken", next)
	}
	for _, target := range targets {
		q := url.Values{"generation": {target.Generation}, "ifGenerationMatch": {target.Generation}}
		if err := g.request(ctx, "DELETE", base+"/"+url.PathEscape(target.Name)+"?"+q.Encode(), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func s3CleanupPrefix(ctx context.Context, client *s3.Client, bucket, prefix string, verify bool) error {
	input := &s3.ListObjectVersionsInput{Bucket: &bucket, Prefix: &prefix}
	if verify {
		input.MaxKeys = aws.Int32(1)
	}
	var previous types.ObjectIdentifier
	for {
		page, err := client.ListObjectVersions(ctx, input)
		if err != nil {
			return fmt.Errorf("list S3 cleanup targets: %w", err)
		}
		objects := make([]types.ObjectIdentifier, 0, len(page.Versions)+len(page.DeleteMarkers))
		for _, v := range page.Versions {
			objects = append(objects, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		for _, v := range page.DeleteMarkers {
			objects = append(objects, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		if len(objects) == 0 {
			if aws.ToBool(page.IsTruncated) {
				return errors.New("truncated S3 listing has no targets")
			}
			return nil
		}
		for _, v := range objects {
			if !strings.HasPrefix(aws.ToString(v.Key), prefix) || aws.ToString(v.VersionId) == "" {
				return errors.New("invalid S3 cleanup target")
			}
		}
		if verify {
			return errors.New("S3 object versions remain after cleanup")
		}
		if aws.ToString(previous.Key) == *objects[0].Key && aws.ToString(previous.VersionId) == *objects[0].VersionId {
			return errors.New("S3 cleanup made no progress")
		}
		previous = objects[0]
		result, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: &bucket, Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)}})
		if err != nil {
			return err
		}
		if len(result.Errors) > 0 {
			return fmt.Errorf("S3 could not remove %d versions", len(result.Errors))
		}
	}
}

func (d *deploymentReconciler) cleanupStorage(ctx context.Context, c userCleanup, verify bool) error {
	env := d.env
	backend := env["BLOB_STORE_BACKEND"]
	prefixes, err := cleanupPrefixes(c, backend)
	if err != nil {
		return err
	}
	switch backend {
	case "gcs":
		g, err := cleanupGoogleClient(env, "devstorage.read_write")
		if err != nil {
			return err
		}
		for _, prefix := range prefixes {
			if err := g.gcsPrefix(ctx, env["BLOB_GCS_BUCKET"], prefix, verify); err != nil {
				return err
			}
		}
	case "s3":
		for _, key := range []string{"BLOB_S3_BUCKET", "BLOB_S3_WORKSPACE_BUCKET", "BLOB_S3_ENDPOINT", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
			if env[key] == "" {
				return fmt.Errorf("missing %s for S3 cleanup", key)
			}
		}
		client := s3.New(s3.Options{
			Region: valueOr(env["AWS_REGION"], "us-east-1"), HTTPClient: cleanupClient(), UsePathStyle: true,
			BaseEndpoint:               aws.String(env["BLOB_S3_ENDPOINT"]),
			Credentials:                credentials.NewStaticCredentialsProvider(env["AWS_ACCESS_KEY_ID"], env["AWS_SECRET_ACCESS_KEY"], ""),
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		})
		for _, prefix := range prefixes {
			for _, bucket := range []string{env["BLOB_S3_BUCKET"], env["BLOB_S3_WORKSPACE_BUCKET"]} {
				if err := s3CleanupPrefix(ctx, client, bucket, prefix, verify); err != nil {
					return err
				}
			}
		}
	default:
		return errors.New("user blob cleanup backend unavailable")
	}
	return nil
}
