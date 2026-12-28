package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const DockerAPIPrefix = "/v1.45"

type DockerResponse struct {
	Status int
	Body   any
	Raw    []byte
}

type DockerEngine interface {
	Request(ctx context.Context, method, path string, body any, headers map[string]string) (*DockerResponse, error)
}

type DockerEngineError struct {
	Status  int
	Message string
}

func (e *DockerEngineError) Error() string {
	return e.Message
}

type unixDockerEngine struct {
	client *http.Client
}

func CreateDockerEngine(socketPath string) DockerEngine {
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	client := &http.Client{
		Transport: &http.Transport{
			IdleConnTimeout: 90 * time.Second,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}
	return &unixDockerEngine{client: client}
}

func parseDockerBody(raw []byte) any {
	if len(raw) == 0 {
		return ""
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return string(raw)
	}
	return parsed
}

func (d *unixDockerEngine) Request(ctx context.Context, method, path string, body any, headers map[string]string) (*DockerResponse, error) {
	var bodyReader io.Reader
	var contentLen int64
	if body != nil {
		raw, err := marshalJSONNoEscape(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
		contentLen = int64(len(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+DockerAPIPrefix+path, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("content-type", "application/json")
		req.ContentLength = contentLen
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &DockerResponse{
		Status: resp.StatusCode,
		Body:   parseDockerBody(raw),
		Raw:    raw,
	}, nil
}

func decodeDockerBody[T any](resp *DockerResponse) (T, error) {
	var out T
	if len(resp.Raw) > 0 {
		if err := json.Unmarshal(resp.Raw, &out); err != nil {
			return out, err
		}
		return out, nil
	}
	if resp.Body == nil {
		return out, nil
	}
	if typed, ok := resp.Body.(T); ok {
		return typed, nil
	}
	if s, ok := resp.Body.(string); ok {
		if s == "" {
			return out, nil
		}
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return out, err
		}
		return out, nil
	}
	raw, err := json.Marshal(resp.Body)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

var dockerHubHosts = map[string]bool{
	"docker.io":            true,
	"index.docker.io":      true,
	"registry-1.docker.io": true,
}

func CanonicalRegistryHost(host string) string {
	if dockerHubHosts[host] {
		return "docker.io"
	}
	return host
}

func RegistryHostOf(imageRef string) string {
	parts := strings.Split(imageRef, "/")
	first := parts[0]
	named := len(parts) > 1 && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost")
	if named {
		return CanonicalRegistryHost(first)
	}
	return "docker.io"
}

func RegistryAuthHeader(registryHost, username, password string) (string, error) {
	payload := struct {
		Username      string `json:"username"`
		Password      string `json:"password"`
		ServerAddress string `json:"serveraddress"`
	}{
		Username:      username,
		Password:      password,
		ServerAddress: registryHost,
	}
	raw, err := marshalJSONNoEscape(payload)
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(raw), nil
}

func encodeURIComponent(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	return b.String()
}

func ImagePullPath(imageRef string) string {
	if at := strings.IndexByte(imageRef, '@'); at >= 0 {
		return "/images/create?fromImage=" + encodeURIComponent(imageRef[:at]) + "&tag=" + encodeURIComponent(imageRef[at+1:])
	}
	lastSlash := strings.LastIndexByte(imageRef, '/')
	colon := strings.LastIndexByte(imageRef, ':')
	if colon > lastSlash {
		return "/images/create?fromImage=" + encodeURIComponent(imageRef[:colon]) + "&tag=" + encodeURIComponent(imageRef[colon+1:])
	}
	return "/images/create?fromImage=" + encodeURIComponent(imageRef) + "&tag=latest"
}

func assertDockerOK(resp *DockerResponse, what string, allowed ...int) error {
	if resp.Status >= 200 && resp.Status < 300 {
		return nil
	}
	for _, code := range allowed {
		if resp.Status == code {
			return nil
		}
	}
	var msg string
	if m, ok := resp.Body.(map[string]any); ok {
		if v, exists := m["message"]; exists {
			msg = fmt.Sprint(v)
		}
	}
	if msg == "" && len(resp.Raw) > 0 {
		var m map[string]any
		if json.Unmarshal(resp.Raw, &m) == nil {
			if v, exists := m["message"]; exists {
				msg = fmt.Sprint(v)
			}
		}
	}
	if msg == "" {
		if len(resp.Raw) > 0 {
			msg = string(resp.Raw)
		} else if resp.Body != nil {
			msg = fmt.Sprint(resp.Body)
		}
	}
	return &DockerEngineError{
		Status:  resp.Status,
		Message: fmt.Sprintf("%s: HTTP %d %s", what, resp.Status, msg),
	}
}

var immutableImageRefRe = regexp.MustCompile(`^(.*)@(sha256:[a-f0-9]{64})$`)

func immutableImageReference(imageRef string) (string, bool) {
	match := immutableImageRefRe.FindStringSubmatch(imageRef)
	if match == nil {
		return "", false
	}
	namePart := match[1]
	digest := match[2]
	tag := strings.LastIndexByte(namePart, ':')
	slash := strings.LastIndexByte(namePart, '/')
	repository := namePart
	if tag > slash {
		repository = namePart[:tag]
	}
	return repository + "@" + digest, true
}

func HasImmutableImage(ctx context.Context, engine DockerEngine, imageRef string) (bool, error) {
	reference, ok := immutableImageReference(imageRef)
	if !ok {
		return false, nil
	}
	resp, err := engine.Request(ctx, http.MethodGet, "/images/"+encodeURIComponent(reference)+"/json", nil, nil)
	if err != nil {
		return false, err
	}
	if resp.Status == http.StatusNotFound {
		return false, nil
	}
	if err := assertDockerOK(resp, "inspect "+reference); err != nil {
		return false, err
	}
	body, err := decodeDockerBody[struct {
		RepoDigests []string `json:"RepoDigests"`
	}](resp)
	if err != nil {
		return false, err
	}
	for _, d := range body.RepoDigests {
		if d == reference {
			return true, nil
		}
	}
	return false, fmt.Errorf("Local image does not match %s", reference)
}

var pullStreamErrorRe = regexp.MustCompile(`"error"\s*:`)

func PullImage(ctx context.Context, engine DockerEngine, imageRef string, registryAuth *string) error {
	headers := map[string]string{}
	if registryAuth != nil {
		headers["X-Registry-Auth"] = *registryAuth
	}
	resp, err := engine.Request(ctx, http.MethodPost, ImagePullPath(imageRef), nil, headers)
	if err != nil {
		return err
	}
	if err := assertDockerOK(resp, "pull "+imageRef); err != nil {
		return err
	}
	var text string
	if s, ok := resp.Body.(string); ok {
		text = s
	} else if len(resp.Raw) > 0 {
		text = string(resp.Raw)
	} else if resp.Body != nil {
		raw, err := json.Marshal(resp.Body)
		if err == nil {
			text = string(raw)
		}
	}
	if pullStreamErrorRe.MatchString(text) {
		tail := lastText(text, 300)
		return &DockerEngineError{
			Status:  resp.Status,
			Message: fmt.Sprintf("pull %s: %s", imageRef, tail),
		}
	}
	return nil
}

type ContainerState struct {
	Status   string `json:"Status,omitempty"`
	Running  bool   `json:"Running,omitempty"`
	Paused   bool   `json:"Paused,omitempty"`
	ExitCode int    `json:"ExitCode,omitempty"`
}

type ContainerConfigView struct {
	Labels map[string]string `json:"Labels,omitempty"`
	Image  string            `json:"Image,omitempty"`
}

type ContainerHostConfigView struct {
	CgroupParent string `json:"CgroupParent,omitempty"`
}

type ContainerSummary struct {
	ID      string            `json:"Id"`
	ImageID string            `json:"ImageID"`
	Names   []string          `json:"Names"`
	Labels  map[string]string `json:"Labels"`
}

type ContainerInspection struct {
	ID         string                   `json:"Id"`
	State      *ContainerState          `json:"State,omitempty"`
	Config     *ContainerConfigView     `json:"Config,omitempty"`
	HostConfig *ContainerHostConfigView `json:"HostConfig,omitempty"`
	Image      string                   `json:"Image,omitempty"`
}

func ListContainers(ctx context.Context, engine DockerEngine, all bool) ([]ContainerSummary, error) {
	query := "all=false"
	if all {
		query = "all=true"
	}
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/json?"+query, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := assertDockerOK(resp, "list containers"); err != nil {
		return nil, err
	}
	list, err := decodeDockerBody[[]ContainerSummary](resp)
	if err != nil {
		return nil, err
	}
	if list == nil {
		return []ContainerSummary{}, nil
	}
	return list, nil
}

func InspectContainer(ctx context.Context, engine DockerEngine, name string) (*ContainerInspection, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/"+encodeURIComponent(name)+"/json", nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.Status == http.StatusNotFound {
		return nil, nil
	}
	if err := assertDockerOK(resp, "inspect "+name); err != nil {
		return nil, err
	}
	c, err := decodeDockerBody[ContainerInspection](resp)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func InspectImageDigests(ctx context.Context, engine DockerEngine, imageID string) ([]string, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/images/"+encodeURIComponent(imageID)+"/json", nil, nil)
	if err != nil {
		return nil, err
	}
	if err := assertDockerOK(resp, "inspect container image"); err != nil {
		return nil, err
	}
	body, err := decodeDockerBody[struct {
		RepoDigests []string `json:"RepoDigests"`
	}](resp)
	if err != nil {
		return nil, err
	}
	if body.RepoDigests == nil {
		return []string{}, nil
	}
	return body.RepoDigests, nil
}

func ContainerPathExists(ctx context.Context, engine DockerEngine, name, path string) (bool, error) {
	resp, err := engine.Request(ctx, http.MethodHead, "/containers/"+encodeURIComponent(name)+"/archive?path="+encodeURIComponent(path), nil, nil)
	if err != nil {
		return false, err
	}
	if resp.Status == http.StatusNotFound {
		return false, nil
	}
	if err := assertDockerOK(resp, fmt.Sprintf("stat %s in %s", path, name)); err != nil {
		return false, err
	}
	return true, nil
}

// readContainerFile returns a file of a container and Docker's status. Anything
// other than a regular file within the limit counts as not found.
func readContainerFile(ctx context.Context, engine DockerEngine, name, path string, limit int64) ([]byte, int, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/containers/"+encodeURIComponent(name)+"/archive?path="+encodeURIComponent(path), nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if resp.Status != http.StatusOK {
		return nil, resp.Status, nil
	}
	archive := tar.NewReader(bytes.NewReader(resp.Raw))
	header, err := archive.Next()
	if err != nil {
		return nil, 0, fmt.Errorf("read %s from %s: %w", path, name, err)
	}
	if header.Typeflag != tar.TypeReg || header.Size > limit {
		return nil, http.StatusNotFound, nil
	}
	raw, err := io.ReadAll(archive)
	return raw, resp.Status, err
}

func RemoveContainerWithOptions(ctx context.Context, engine DockerEngine, nameOrID string, removeVolumes bool) error {
	volFlag := "false"
	if removeVolumes {
		volFlag = "true"
	}
	resp, err := engine.Request(ctx, http.MethodDelete, "/containers/"+encodeURIComponent(nameOrID)+"?force=true&v="+volFlag, nil, nil)
	if err != nil {
		return err
	}
	return assertDockerOK(resp, "remove "+nameOrID, http.StatusNotFound)
}

func RemoveContainer(ctx context.Context, engine DockerEngine, name string) error {
	return RemoveContainerWithOptions(ctx, engine, name, false)
}

func CreateContainer(ctx context.Context, engine DockerEngine, name string, config any) (string, error) {
	resp, err := engine.Request(ctx, http.MethodPost, "/containers/create?name="+encodeURIComponent(name), config, nil)
	if err != nil {
		return "", err
	}
	if err := assertDockerOK(resp, "create "+name); err != nil {
		return "", err
	}
	body, err := decodeDockerBody[struct {
		ID string `json:"Id"`
	}](resp)
	if err != nil {
		return "", err
	}
	return body.ID, nil
}

func StartContainer(ctx context.Context, engine DockerEngine, name string) error {
	resp, err := engine.Request(ctx, http.MethodPost, "/containers/"+encodeURIComponent(name)+"/start", nil, nil)
	if err != nil {
		return err
	}
	return assertDockerOK(resp, "start "+name, http.StatusNotModified)
}

func WaitContainer(ctx context.Context, engine DockerEngine, name string) (int, error) {
	resp, err := engine.Request(ctx, http.MethodPost, "/containers/"+encodeURIComponent(name)+"/wait", nil, nil)
	if err != nil {
		return 0, err
	}
	if err := assertDockerOK(resp, "wait "+name); err != nil {
		return 0, err
	}
	body, err := decodeDockerBody[struct {
		StatusCode int `json:"StatusCode"`
	}](resp)
	if err != nil {
		return 0, err
	}
	return body.StatusCode, nil
}

func SetContainerPaused(ctx context.Context, engine DockerEngine, name string, paused bool) error {
	action := "unpause"
	if paused {
		action = "pause"
	}
	resp, err := engine.Request(ctx, http.MethodPost, "/containers/"+encodeURIComponent(name)+"/"+action, nil, nil)
	if err != nil {
		return err
	}
	return assertDockerOK(resp, action+" "+name)
}

func SetContainerRestartPolicy(ctx context.Context, engine DockerEngine, name, policy string) error {
	payload := map[string]any{
		"RestartPolicy": map[string]string{"Name": policy},
	}
	resp, err := engine.Request(ctx, http.MethodPost, "/containers/"+encodeURIComponent(name)+"/update", payload, nil)
	if err != nil {
		return err
	}
	return assertDockerOK(resp, "restart policy "+name)
}

type ImagePruneResult struct {
	ImagesDeleted  int
	SpaceReclaimed int64
}

func PruneUnusedImages(ctx context.Context, engine DockerEngine) (ImagePruneResult, error) {
	filterRaw, _ := json.Marshal(map[string][]string{"dangling": {"false"}})
	resp, err := engine.Request(ctx, http.MethodPost, "/images/prune?filters="+encodeURIComponent(string(filterRaw)), nil, nil)
	if err != nil {
		return ImagePruneResult{}, err
	}
	if err := assertDockerOK(resp, "prune images"); err != nil {
		return ImagePruneResult{}, err
	}
	body, err := decodeDockerBody[struct {
		ImagesDeleted []struct {
			Deleted string `json:"Deleted"`
		} `json:"ImagesDeleted"`
		SpaceReclaimed int64 `json:"SpaceReclaimed"`
	}](resp)
	if err != nil {
		return ImagePruneResult{}, err
	}
	deleted := 0
	for _, entry := range body.ImagesDeleted {
		if entry.Deleted != "" {
			deleted++
		}
	}
	return ImagePruneResult{
		ImagesDeleted:  deleted,
		SpaceReclaimed: body.SpaceReclaimed,
	}, nil
}

func RemoveUnusedImagesExcept(ctx context.Context, engine DockerEngine, wanted []string) (int, error) {
	resp, err := engine.Request(ctx, http.MethodGet, "/images/json", nil, nil)
	if err != nil {
		return 0, err
	}
	if err := assertDockerOK(resp, "list images"); err != nil {
		return 0, err
	}
	images, err := decodeDockerBody[[]struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
	}](resp)
	if err != nil {
		return 0, err
	}
	keep := make(map[string]bool)
	for _, imageRef := range wanted {
		id, err := localImageID(ctx, engine, imageRef)
		if err != nil {
			return 0, err
		}
		keep[id] = true
	}
	containers, err := ListContainers(ctx, engine, true)
	if err != nil {
		return 0, err
	}
	for _, container := range containers {
		keep[container.ImageID] = true
	}
	removed := 0
	var errs []error
	for _, image := range images {
		if keep[image.ID] {
			continue
		}
		if err := removeImage(ctx, engine, image.ID, slices.Concat(image.RepoTags, image.RepoDigests)); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

func removeImage(ctx context.Context, engine DockerEngine, id string, names []string) error {
	err := deleteImage(ctx, engine, id)
	var conflict *DockerEngineError
	if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict || len(names) < 2 {
		return err
	}
	// Without force, Docker refuses to delete an image by ID while several repositories name it.
	for _, name := range names {
		if err := deleteImage(ctx, engine, name); err != nil {
			return err
		}
	}
	return nil
}

func deleteImage(ctx context.Context, engine DockerEngine, ref string) error {
	resp, err := engine.Request(ctx, http.MethodDelete, "/images/"+encodeURIComponent(ref), nil, nil)
	if err != nil {
		return err
	}
	return assertDockerOK(resp, "remove image "+ref, http.StatusNotFound)
}

func localImageID(ctx context.Context, engine DockerEngine, imageRef string) (string, error) {
	if reference, ok := immutableImageReference(imageRef); ok {
		imageRef = reference
	}
	resp, err := engine.Request(ctx, http.MethodGet, "/images/"+encodeURIComponent(imageRef)+"/json", nil, nil)
	if err != nil {
		return "", err
	}
	if resp.Status == http.StatusNotFound {
		return "", nil
	}
	if err := assertDockerOK(resp, "inspect "+imageRef); err != nil {
		return "", err
	}
	body, err := decodeDockerBody[struct {
		ID string `json:"Id"`
	}](resp)
	if err != nil {
		return "", err
	}
	if body.ID == "" {
		return "", fmt.Errorf("inspect %s: no image ID", imageRef)
	}
	return body.ID, nil
}
