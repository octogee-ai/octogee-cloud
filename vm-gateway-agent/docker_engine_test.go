package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDockerUnixSocketInspectAndSubpath(t *testing.T) {
	client, _ := newPipeHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if !strings.HasPrefix(r.URL.Path, "/v1.45/") {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"message":"Minimum supported API version is 1.44"}`))
			return
		}
		if r.URL.Path == "/v1.45/containers/octogee-gateway/json" {
			_, _ = w.Write([]byte(`{"Id":"container-on-docker-29"}`))
			return
		}
		if r.URL.Path == "/v1.45/containers/create" {
			raw, _ := io.ReadAll(r.Body)
			var cfg map[string]any
			_ = json.Unmarshal(raw, &cfg)
			hc := cfg["HostConfig"].(map[string]any)
			mounts := hc["Mounts"].([]any)
			m0 := mounts[0].(map[string]any)
			vo := m0["VolumeOptions"].(map[string]any)
			if vo["Subpath"] != "projects" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"message":"VolumeOptions.Subpath needs API v1.45 or newer"}`))
				return
			}
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"Id":"gateway-with-project-subpath"}`))
		}
	}))

	engine := &unixDockerEngine{client: client}
	insp, err := InspectContainer(context.Background(), engine, "octogee-gateway")
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if insp == nil || insp.ID != "container-on-docker-29" {
		t.Fatalf("unexpected inspect: %+v", insp)
	}

	id, err := CreateContainer(context.Background(), engine, "octogee-gateway", map[string]any{
		"HostConfig": map[string]any{
			"Mounts": []map[string]any{
				{
					"Type":          "volume",
					"Source":        "project-materializations",
					"Target":        "/work/materialized",
					"VolumeOptions": map[string]any{"Subpath": "projects", "NoCopy": true},
				},
			},
		},
	})
	if err != nil || id != "gateway-with-project-subpath" {
		t.Fatalf("CreateContainer: %q, %v", id, err)
	}
}

func TestDockerInspectDeadlineCancellation(t *testing.T) {
	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				t.Cleanup(func() {
					_ = c1.Close()
					_ = c2.Close()
				})
				return c1, nil
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := InspectContainer(ctx, &unixDockerEngine{client: client}, "octogee-gateway")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
}

func TestImageReferencesAndAuthHeader(t *testing.T) {
	if got := RegistryHostOf("us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc"); got != "us-central1-docker.pkg.dev" {
		t.Fatalf("got %q", got)
	}
	if got := RegistryHostOf("localhost:5000/x"); got != "localhost:5000" {
		t.Fatalf("got %q", got)
	}
	if got := RegistryHostOf("nginx"); got != "docker.io" {
		t.Fatalf("got %q", got)
	}
	for _, img := range []string{"org/img:1", "docker.io/org/img", "index.docker.io/org/img", "registry-1.docker.io/org/img"} {
		if got := RegistryHostOf(img); got != "docker.io" {
			t.Fatalf("RegistryHostOf(%q) = %q", img, got)
		}
	}
	if got := RegistryHostOf("localhost/x"); got != "localhost" {
		t.Fatalf("got %q", got)
	}
	if got := RegistryHostOf("docker.io.example/org/img"); got != "docker.io.example" {
		t.Fatalf("got %q", got)
	}
	if got := ImagePullPath("us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc"); got != "/images/create?fromImage=us-central1-docker.pkg.dev%2Foctogee%2Foctogee%2Fgateway&tag=main.abc" {
		t.Fatalf("got %q", got)
	}
	if got := ImagePullPath("r/x@sha256:abc"); got != "/images/create?fromImage=r%2Fx&tag=sha256%3Aabc" {
		t.Fatalf("got %q", got)
	}
	if got := ImagePullPath("localhost:5000/x"); got != "/images/create?fromImage=localhost%3A5000%2Fx&tag=latest" {
		t.Fatalf("got %q", got)
	}

	paddedRe := regexp.MustCompile(`^(?:[A-Za-z0-9_-]{4})*(?:[A-Za-z0-9_-]{2}==|[A-Za-z0-9_-]{3}=)?$`)
	for _, token := range []string{"ya29.x", "ya29.xy", "ya29.xyz", "token>with?symbols"} {
		encoded, err := RegistryAuthHeader("us-central1-docker.pkg.dev", "oauth2accesstoken", token)
		if err != nil {
			t.Fatal(err)
		}
		if !paddedRe.MatchString(encoded) {
			t.Fatalf("encoded %q is not padded base64url", encoded)
		}
		raw, err := base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"username": "oauth2accesstoken", "password": token, "serveraddress": "us-central1-docker.pkg.dev"}
		if !reflect.DeepEqual(decoded, want) {
			t.Fatalf("decoded = %v, want %v", decoded, want)
		}
	}
}

type scriptedDockerCall struct {
	method  string
	path    string
	headers map[string]string
}

type scriptedDocker struct {
	calls     []scriptedDockerCall
	responses []DockerResponse
}

func (s *scriptedDocker) Request(_ context.Context, method, path string, _ any, headers map[string]string) (*DockerResponse, error) {
	s.calls = append(s.calls, scriptedDockerCall{method: method, path: path, headers: headers})
	next := s.responses[0]
	s.responses = s.responses[1:]
	return &next, nil
}

func TestDockerEngineHelpers(t *testing.T) {
	hdr, _ := RegistryAuthHeader("us-central1-docker.pkg.dev", "oauth2accesstoken", "tok")
	okEngine := &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: "{\"status\":\"Pulling\"}\n{\"status\":\"Downloaded\"}"}}}
	if err := PullImage(context.Background(), okEngine, "us-central1-docker.pkg.dev/o/o/gateway:t", &hdr); err != nil {
		t.Fatal(err)
	}
	if okEngine.calls[0].headers["X-Registry-Auth"] != hdr {
		t.Fatal("missing X-Registry-Auth")
	}

	failed := &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: "{\"status\":\"Pulling\"}\n{\"error\":\"manifest unknown\"}"}}}
	if err := PullImage(context.Background(), failed, "r/x:t", &hdr); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("expected manifest unknown, got %v", err)
	}

	denied := &scriptedDocker{responses: []DockerResponse{{Status: 401, Body: map[string]any{"message": "unauthorized"}}}}
	var de *DockerEngineError
	if err := PullImage(context.Background(), denied, "r/x:t", &hdr); !errors.As(err, &de) || de.Status != 401 {
		t.Fatalf("expected DockerEngineError 401, got %v", err)
	}

	anon := &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: "{\"status\":\"Downloaded\"}"}}}
	if err := PullImage(context.Background(), anon, "ghcr.io/o/gateway:t", nil); err != nil || len(anon.calls[0].headers) != 0 {
		t.Fatalf("unexpected anon pull: %v, %+v", err, anon.calls[0].headers)
	}

	present := &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: ""}}}
	exists, err := ContainerPathExists(context.Background(), present, "octogee-host-probe", "/octogee-host-bin/x")
	if err != nil || !exists || present.calls[0].method != "HEAD" || present.calls[0].path != "/containers/octogee-host-probe/archive?path=%2Foctogee-host-bin%2Fx" {
		t.Fatalf("unexpected path exists: %v %v %+v", exists, err, present.calls[0])
	}
	absent := &scriptedDocker{responses: []DockerResponse{{Status: 404, Body: ""}}}
	if ok, err := ContainerPathExists(context.Background(), absent, "octogee-host-probe", "/x"); err != nil || ok {
		t.Fatalf("expected false, nil; got %v, %v", ok, err)
	}
	boom := &scriptedDocker{responses: []DockerResponse{{Status: 500, Body: map[string]any{"message": "boom"}}}}
	if _, err := ContainerPathExists(context.Background(), boom, "octogee-host-probe", "/x"); err == nil || !strings.Contains(err.Error(), "stat /x in octogee-host-probe: HTTP 500 boom") {
		t.Fatalf("unexpected err: %v", err)
	}

	missingInsp, err := InspectContainer(context.Background(), &scriptedDocker{responses: []DockerResponse{{Status: 404, Body: map[string]any{"message": "no such container"}}}}, "octogee-gateway")
	if err != nil || missingInsp != nil {
		t.Fatalf("expected nil, nil")
	}
	foundInsp, err := InspectContainer(context.Background(), &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: map[string]any{"Id": "abc"}}}}, "octogee-gateway")
	if err != nil || foundInsp == nil || foundInsp.ID != "abc" {
		t.Fatalf("expected abc, got %+v, %v", foundInsp, err)
	}
	if err := RemoveContainer(context.Background(), &scriptedDocker{responses: []DockerResponse{{Status: 404, Body: map[string]any{}}}}, "octogee-gateway"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveContainer(context.Background(), &scriptedDocker{responses: []DockerResponse{{Status: 500, Body: map[string]any{"message": "boom"}}}}, "octogee-gateway"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom, got %v", err)
	}
}

func TestHasImmutableImage(t *testing.T) {
	ref := "registry.example/image@sha256:" + strings.Repeat("a", 64)
	for _, status := range []int{200, 404, 500} {
		eng := &scriptedDocker{responses: []DockerResponse{{Status: status, Body: map[string]any{"RepoDigests": []string{ref}, "message": "unavailable"}}}}
		res, err := HasImmutableImage(context.Background(), eng, strings.Replace(ref, "@", ":deadbee@", 1))
		if status == 500 {
			if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
				t.Fatalf("expected HTTP 500, got %v", err)
			}
		} else if err != nil || res != (status == 200) {
			t.Fatalf("status=%d res=%v err=%v", status, res, err)
		}
		if eng.calls[0].method != "GET" || eng.calls[0].path != "/images/"+encodeURIComponent(ref)+"/json" {
			t.Fatalf("unexpected call: %+v", eng.calls[0])
		}
	}

	eng := &scriptedDocker{responses: []DockerResponse{{Status: 200, Body: map[string]any{"RepoDigests": []string{}}}}}
	if has, err := HasImmutableImage(context.Background(), eng, "registry.example/image:latest"); err != nil || has || len(eng.calls) != 0 {
		t.Fatalf("mutable tag should not query docker: has=%v err=%v calls=%d", has, err, len(eng.calls))
	}
	if _, err := HasImmutableImage(context.Background(), eng, ref); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected mismatch error, got %v", err)
	}
}

func TestRemoveUnusedImagesExceptRemovesNothingWhenAWantedImageCannotBeInspected(t *testing.T) {
	eng := &scriptedDocker{responses: []DockerResponse{
		{Status: 200, Body: []map[string]any{{"Id": "sha256:" + strings.Repeat("a", 64)}}},
		{Status: 500, Body: map[string]any{"message": "unavailable"}},
		{Status: 200, Body: []any{}},
	}}
	if _, err := RemoveUnusedImagesExcept(context.Background(), eng, []string{"registry.example/image:latest"}); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("expected the inspect error, got %v", err)
	}
	for _, call := range eng.calls {
		if call.method == http.MethodDelete {
			t.Fatalf("removed %s without knowing the wanted images", call.path)
		}
	}
}

func TestRemoveUnusedImagesExceptDoesNotFollowAMovedTag(t *testing.T) {
	unused := "sha256:" + strings.Repeat("a", 64)
	eng := &scriptedDocker{responses: []DockerResponse{
		{Status: 200, Body: []map[string]any{{"Id": unused, "RepoTags": []string{"registry.example/image:latest"}}}},
		{Status: 200, Body: []map[string]any{}},
		{Status: 200, Body: []any{}},
	}}
	removed, err := RemoveUnusedImagesExcept(context.Background(), eng, nil)
	if err != nil || removed != 1 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	for _, call := range eng.calls {
		if call.method == http.MethodDelete && call.path != "/images/"+encodeURIComponent(unused) {
			t.Fatalf("deleted %s, which may name another image by now", call.path)
		}
	}
}
