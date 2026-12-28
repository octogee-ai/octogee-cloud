package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return pipeAddr("mempipe")
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, ctx.Err()
	}
}

func newPipeHTTPClient(t *testing.T, handler http.Handler) (*http.Client, func()) {
	t.Helper()
	ln := newPipeListener()
	srv := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:       ln.DialContext,
			DisableKeepAlives: true,
		},
	}
	cleanup := func() {
		_ = ln.Close()
		_ = srv.Close()
		<-done
	}
	t.Cleanup(cleanup)
	return client, cleanup
}

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body any, headers ...map[string]string) *http.Response {
	raw, _ := json.Marshal(body)
	h := make(http.Header)
	h.Set("content-type", "application/json")
	for _, extra := range headers {
		for k, v := range extra {
			h.Set(k, v)
		}
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(stringReader(string(raw))),
	}
}

func textResponse(status int, body string, headers ...map[string]string) *http.Response {
	h := make(http.Header)
	for _, extra := range headers {
		for k, v := range extra {
			h.Set(k, v)
		}
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(stringReader(body)),
	}
}

type stringReadCloser struct {
	s string
	i int
}

func stringReader(s string) *stringReadCloser {
	return &stringReadCloser{s: s}
}

func (r *stringReadCloser) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func int64Ptr(i int64) *int64 { return &i }

func bundleFixture() *GatewayVmRuntimeBundle {
	ns := "shared-demo"
	desktop := "omarchy"
	initCmd := []string{"sh", "-c", "cp -rn /etc/skel/. /home/node/"}
	subPathSecret := "secret-resolver.mjs"
	return &GatewayVmRuntimeBundle{
		Version:         "v1",
		GatewayID:       "b-x",
		Namespace:       &ns,
		ImageRepository: "us-central1-docker.pkg.dev/octogee/octogee/gateway",
		ImageTag:        "main.abc",
		Desktop:         &desktop,
		Init: &GatewayVmRuntimeContainer{
			Name:    "fix-perms",
			Image:   "us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc",
			Env:     map[string]string{"OPENCLAW_GATEWAY_TOKEN": "gwtoken"},
			Command: &initCmd,
			Args:    nil,
			Mounts: []GatewayVmRuntimeMount{
				{Volume: "data", MountPath: "/home/node", ReadOnly: false, SubPath: nil},
				{Volume: "secret-resolver", MountPath: "/octogee-secret-resolver", ReadOnly: false, SubPath: nil},
			},
		},
		Containers: []GatewayVmRuntimeContainer{
			{
				Name:    "gateway",
				Image:   "us-central1-docker.pkg.dev/octogee/octogee/gateway:main.abc",
				Env:     map[string]string{"GATEWAY_ID": "b-x", "POD_UID": "", "K8S_NAMESPACE": "shared-demo"},
				Command: nil,
				Args:    nil,
				Mounts: []GatewayVmRuntimeMount{
					{Volume: "data", MountPath: "/home/node", ReadOnly: false, SubPath: nil},
					{Volume: "secret-resolver", MountPath: "/octogee/scripts/secret-resolver.mjs", ReadOnly: true, SubPath: &subPathSecret},
					{Volume: "gateway-broker-sa-token", MountPath: "/var/run/secrets/octogee-gateway-broker", ReadOnly: true, SubPath: nil},
				},
			},
			{
				Name:    "gateway-edge",
				Image:   "us-central1-docker.pkg.dev/octogee/octogee/gateway-edge:main.abc",
				Env:     map[string]string{"GATEWAY_ID": "b-x", "PORT": "3001"},
				Command: nil,
				Args:    nil,
				Mounts: []GatewayVmRuntimeMount{
					{Volume: "data", MountPath: "/home/node", ReadOnly: false, SubPath: nil},
					{Volume: "k8s-api-token", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true, SubPath: nil},
				},
			},
		},
		Volumes: []GatewayVmRuntimeVolume{
			{Name: "data", Kind: "emptyDir"},
			{Name: "secret-resolver", Kind: "emptyDir"},
			{Name: "gateway-broker-sa-token", Kind: "identityToken", Audience: "octogee-api"},
			{Name: "k8s-api-token", Kind: "kubernetesApi"},
		},
		HostAliases: map[string]string{"octogee-api.shared-demo.svc.cluster.local": "10.128.9.9"},
		Kubernetes:  &GatewayVmKubernetes{APIHost: "10.128.0.2", APIPort: "443", CACert: "CA-PEM"},
		RenderedAt:  1,
	}
}

func homeBundleFixture() *GatewayVmRuntimeBundle {
	b := bundleFixture()
	b.BuilderIdentity = &RuntimeUserIdentity{OwnerUID: "uid-bob", BuilderSlug: "bob"}
	return b
}

type fakeContainerEntry struct {
	Config  map[string]any
	Running bool
	Paused  bool
}

type fakeDocker struct {
	mu         sync.Mutex
	volumes    map[string]map[string]any
	containers map[string]*fakeContainerEntry
	log        []string
	pruneCode  int
	pruneBody  any
	hostBin    map[string]bool
	// desktopPassword answers a read of the desktop service's VNC password file.
	desktopPassword func() (*string, error)
	agentImage      *string
	override        func(ctx context.Context, method, path string, body any, headers map[string]string) (*DockerResponse, bool, error)
}

func newFakeDocker() *fakeDocker {
	img := "sha256:" + repeatChar("c", 64)
	return &fakeDocker{
		volumes:    make(map[string]map[string]any),
		containers: make(map[string]*fakeContainerEntry),
		pruneCode:  200,
		pruneBody:  map[string]any{"ImagesDeleted": nil, "SpaceReclaimed": 0},
		hostBin:    map[string]bool{"octo-desktop-openclaw-vnc": true},
		agentImage: &img,
	}
}

func (f *fakeDocker) desktopPasswordArchive() (*DockerResponse, error) {
	var password *string
	if f.desktopPassword != nil {
		var err error
		if password, err = f.desktopPassword(); err != nil {
			return nil, err
		}
	}
	if password == nil {
		return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such file"}}, nil
	}
	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	if err := w.WriteHeader(&tar.Header{Name: "password", Typeflag: tar.TypeReg, Mode: 0o600, Uid: 1000, Gid: 1000, Size: int64(len(*password))}); err != nil {
		return nil, err
	}
	if _, err := w.Write([]byte(*password)); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return &DockerResponse{Status: 200, Raw: archive.Bytes()}, nil
}

func (f *fakeDocker) Request(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, error) {
	if f.override != nil {
		resp, handled, err := f.override(ctx, method, reqPath, body, headers)
		if handled || err != nil {
			return resp, err
		}
	}
	if method == http.MethodGet && reqPath == "/containers/octogee-desktop-node/archive?path="+encodeURIComponent("/run/user/1000/octogee-openclaw-vnc/password") {
		return f.desktopPasswordArchive()
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	basePath := reqPath
	if idx := indexByte(reqPath, '?'); idx >= 0 {
		basePath = reqPath[:idx]
	}
	f.log = append(f.log, method+" "+basePath)

	nameOf := func(p string) string {
		trimmed := p
		if idx := indexByte(trimmed, '?'); idx >= 0 {
			trimmed = trimmed[:idx]
		}
		parts := splitSlash(trimmed)
		if len(parts) >= 3 {
			u, _ := url.PathUnescape(parts[2])
			return u
		}
		return ""
	}

	switch reqPath {
	case "/containers/octogee-gateway/exec":
		return &DockerResponse{Status: 201, Body: map[string]string{"Id": "gateway-cli"}}, nil
	case "/exec/gateway-cli/start":
		return &DockerResponse{Status: 200, Raw: dockerMultiplexFrame(1, `{"sandboxes":[],"next_page_token":""}`)}, nil
	case "/exec/gateway-cli/json":
		return &DockerResponse{Status: 200, Body: map[string]any{"Running": false, "ExitCode": 0}}, nil
	}
	if reqPath == "/info" {
		return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": "/var/lib/docker"}}, nil
	}
	if hasPrefix(reqPath, "/volumes?") {
		vols := make([]map[string]any, 0, len(f.volumes))
		for _, v := range f.volumes {
			vols = append(vols, v)
		}
		return &DockerResponse{Status: 200, Body: map[string]any{"Volumes": vols}}, nil
	}
	if hasPrefix(reqPath, "/containers/json?") {
		out := make([]map[string]any, 0, len(f.containers))
		for name, c := range f.containers {
			var binds []string
			if hc, ok := c.Config["HostConfig"].(map[string]any); ok {
				if rawBinds, ok := hc["Binds"].([]any); ok {
					for _, b := range rawBinds {
						if s, ok := b.(string); ok {
							binds = append(binds, s)
						}
					}
				} else if sb, ok := hc["Binds"].([]string); ok {
					binds = append(binds, sb...)
				}
			}
			mounts := make([]map[string]any, 0, len(binds))
			for _, bind := range binds {
				src := bind
				if idx := indexByte(bind, ':'); idx >= 0 {
					src = bind[:idx]
				}
				if hasPrefix(src, "/") {
					mounts = append(mounts, map[string]any{"Type": "bind", "Source": src})
				} else {
					mounts = append(mounts, map[string]any{"Type": "volume", "Name": src, "Source": "/var/lib/docker/volumes/" + src + "/_data"})
				}
			}
			var labels any
			if l, ok := c.Config["Labels"]; ok {
				labels = l
			}
			image, _ := c.Config["Image"].(string)
			out = append(out, map[string]any{
				"Id":      name,
				"ImageID": image[strings.IndexByte(image, '@')+1:],
				"Names":   []string{"/" + name},
				"Labels":  labels,
				"Mounts":  mounts,
			})
		}
		return &DockerResponse{Status: 200, Body: out}, nil
	}
	if hasPrefix(reqPath, "/volumes/") {
		vName, _ := url.PathUnescape(reqPath[len("/volumes/"):])
		if method == http.MethodGet {
			if v, ok := f.volumes[vName]; ok {
				return &DockerResponse{Status: 200, Body: v}, nil
			}
			return &DockerResponse{Status: 404, Body: map[string]any{}}, nil
		}
		delete(f.volumes, vName)
		return &DockerResponse{Status: 204, Body: ""}, nil
	}
	if method == http.MethodGet && reqPath == "/containers/octo-gateway-agent/json" {
		if f.agentImage != nil {
			return &DockerResponse{Status: 200, Body: map[string]any{
				"Id":     "agent",
				"Image":  *f.agentImage,
				"State":  map[string]any{"Running": true, "Paused": false},
				"Config": map[string]any{"Image": "registry.example/actual@sha256:" + repeatChar("a", 64)},
			}}, nil
		}
		return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, nil
	}
	if method == http.MethodGet && hasPrefix(reqPath, "/images/") {
		return &DockerResponse{Status: 200, Body: map[string]any{"RepoDigests": []string{"registry.example/actual@sha256:" + repeatChar("a", 64)}}}, nil
	}
	if method == http.MethodHead && containsSub(reqPath, "/archive?") {
		c := f.containers[nameOf(reqPath)]
		parsed, _ := url.Parse("http://x" + reqPath)
		target := parsed.Query().Get("path")
		hc := c.Config["HostConfig"].(map[string]any)
		var bind string
		switch b := hc["Binds"].(type) {
		case []any:
			bind = b[0].(string)
		case []string:
			bind = b[0]
		}
		parts := splitColon(bind)
		containerDir := parts[1]
		fileName := target[len(containerDir)+1:]
		if f.hostBin[fileName] {
			return &DockerResponse{Status: 200, Body: ""}, nil
		}
		return &DockerResponse{Status: 404, Body: ""}, nil
	}
	if hasPrefix(reqPath, "/images/create") {
		return &DockerResponse{Status: 200, Body: `{"status":"ok"}`}, nil
	}
	if hasPrefix(reqPath, "/images/prune") {
		return &DockerResponse{Status: f.pruneCode, Body: f.pruneBody}, nil
	}
	if method == http.MethodGet && hasSuffix(reqPath, "/json") {
		n := nameOf(reqPath)
		c, ok := f.containers[n]
		if !ok {
			return &DockerResponse{Status: 404, Body: map[string]any{"message": "no such container"}}, nil
		}
		bodyMap := map[string]any{
			"Id":     n,
			"Image":  "sha256:" + repeatChar("b", 64),
			"State":  map[string]any{"Running": c.Running, "Paused": c.Paused},
			"Config": map[string]any{"Image": c.Config["Image"], "Labels": c.Config["Labels"]},
		}
		if hc, ok := c.Config["HostConfig"].(map[string]any); ok {
			bodyMap["HostConfig"] = hc
		}
		return &DockerResponse{
			Status: 200,
			Body:   bodyMap,
		}, nil
	}
	if method == http.MethodDelete {
		delete(f.containers, nameOf(reqPath))
		return &DockerResponse{Status: 204, Body: ""}, nil
	}
	if hasPrefix(reqPath, "/containers/create") {
		parsed, _ := url.Parse("http://x" + reqPath)
		n := parsed.Query().Get("name")
		raw, _ := marshalJSONNoEscape(body)
		var cfg map[string]any
		_ = json.Unmarshal(raw, &cfg)
		f.containers[n] = &fakeContainerEntry{Config: cfg, Running: false}
		return &DockerResponse{Status: 201, Body: map[string]any{"Id": n}}, nil
	}
	if hasSuffix(reqPath, "/update") {
		c := f.containers[nameOf(reqPath)]
		raw, _ := marshalJSONNoEscape(body)
		var upd map[string]any
		_ = json.Unmarshal(raw, &upd)
		c.Config["HostConfig"].(map[string]any)["RestartPolicy"] = upd["RestartPolicy"]
		return &DockerResponse{Status: 200, Body: map[string]any{}}, nil
	}
	if hasSuffix(reqPath, "/pause") || hasSuffix(reqPath, "/unpause") {
		f.containers[nameOf(reqPath)].Paused = hasSuffix(reqPath, "/pause")
		return &DockerResponse{Status: 204, Body: ""}, nil
	}
	if hasSuffix(reqPath, "/start") {
		f.containers[nameOf(reqPath)].Running = true
		return &DockerResponse{Status: 204, Body: ""}, nil
	}
	if hasSuffix(reqPath, "/wait") {
		f.containers[nameOf(reqPath)].Running = false
		return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 0}}, nil
	}
	return nil, errors.New("unexpected " + method + " " + reqPath)
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func splitSlash(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func splitColon(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }
func hasSuffix(s, p string) bool { return len(s) >= len(p) && s[len(s)-len(p):] == p }
func containsSub(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
func repeatChar(c string, n int) string {
	out := make([]byte, 0, len(c)*n)
	for i := 0; i < n; i++ {
		out = append(out, c...)
	}
	return string(out)
}

type fakeAgentFile struct {
	content string
	mode    os.FileMode
}

type fakeAgentFs struct {
	mu         sync.Mutex
	files      map[string]fakeAgentFile
	dirs       map[string]bool
	chowns     []string
	chownCalls []struct {
		path     string
		uid, gid int
	}
	chmods      map[string]os.FileMode
	diskUsageFn func(path string) (GatewayVmDiskSample, error)
	writeHook   func(path, content string, mode os.FileMode)
}

func newFakeAgentFs(diskUsageFn func(string) (GatewayVmDiskSample, error)) *fakeAgentFs {
	return &fakeAgentFs{
		files:       make(map[string]fakeAgentFile),
		dirs:        make(map[string]bool),
		chmods:      make(map[string]os.FileMode),
		diskUsageFn: diskUsageFn,
	}
}

func (f *fakeAgentFs) Mkdir(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[p] = true
	return nil
}

func (f *fakeAgentFs) WriteFile(p, content string, mode os.FileMode) error {
	if f.writeHook != nil {
		f.writeHook(p, content, mode)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = fakeAgentFile{content: content, mode: mode}
	return nil
}

func (f *fakeAgentFs) ReadFile(p string) (*string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.files[p]
	if !ok {
		return nil, nil
	}
	s := v.content
	return &s, nil
}

func (f *fakeAgentFs) ReadDir(p string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix := strings.TrimRight(p, "/") + "/"
	seen := make(map[string]bool)
	for filePath := range f.files {
		if strings.HasPrefix(filePath, prefix) {
			rest := filePath[len(prefix):]
			if rest != "" && !strings.Contains(rest, "/") {
				seen[rest] = true
			}
		}
	}
	for dirPath := range f.dirs {
		if strings.HasPrefix(dirPath, prefix) {
			rest := dirPath[len(prefix):]
			if rest != "" && !strings.Contains(rest, "/") {
				seen[rest] = true
			}
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

type fakeFileInfo struct {
	name  string
	size  int64
	mode  os.FileMode
	isDir bool
}

func (i fakeFileInfo) Name() string       { return i.name }
func (i fakeFileInfo) Size() int64        { return i.size }
func (i fakeFileInfo) Mode() os.FileMode  { return i.mode }
func (i fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (i fakeFileInfo) IsDir() bool        { return i.isDir }
func (i fakeFileInfo) Sys() any           { return nil }

func (f *fakeAgentFs) Lstat(p string) (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clean := strings.TrimRight(p, "/")
	if v, ok := f.files[clean]; ok {
		return fakeFileInfo{name: path.Base(clean), size: int64(len(v.content)), mode: v.mode & os.ModePerm}, nil
	}
	if f.dirs[clean] {
		return fakeFileInfo{name: path.Base(clean), mode: os.ModeDir | 0o755, isDir: true}, nil
	}
	prefix := clean + "/"
	for k := range f.files {
		if strings.HasPrefix(k, prefix) {
			return fakeFileInfo{name: path.Base(clean), mode: os.ModeDir | 0o755, isDir: true}, nil
		}
	}
	for k := range f.dirs {
		if strings.HasPrefix(k, prefix) {
			return fakeFileInfo{name: path.Base(clean), mode: os.ModeDir | 0o755, isDir: true}, nil
		}
	}
	return nil, os.ErrNotExist
}

func (f *fakeAgentFs) Remove(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, p)
	delete(f.dirs, p)
	return nil
}

func (f *fakeAgentFs) RemoveAll(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	clean := strings.TrimRight(p, "/")
	prefix := clean + "/"
	delete(f.files, clean)
	delete(f.dirs, clean)
	for k := range f.files {
		if strings.HasPrefix(k, prefix) {
			delete(f.files, k)
		}
	}
	for k := range f.dirs {
		if strings.HasPrefix(k, prefix) {
			delete(f.dirs, k)
		}
	}
	return nil
}

func (f *fakeAgentFs) Chown(p string, uid, gid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chowns = append(f.chowns, p)
	f.chownCalls = append(f.chownCalls, struct {
		path     string
		uid, gid int
	}{p, uid, gid})
	return nil
}

func (f *fakeAgentFs) Chmod(p string, mode os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chmods[p] = mode
	return nil
}

func (f *fakeAgentFs) DiskUsage(p string) (GatewayVmDiskSample, error) {
	return f.diskUsageFn(p)
}

type fakeMetadata struct {
	identityTokenFn func(ctx context.Context, audience string) (string, error)
	accessTokenFn   func(ctx context.Context) (string, error)
	identityFn      func(ctx context.Context) (InstanceIdentity, error)
	attributeFn     func(ctx context.Context, key string) (*string, error)
	preemptedFn     func(ctx context.Context, waitForChange bool) (bool, error)
}

func (m *fakeMetadata) IdentityToken(ctx context.Context, audience string) (string, error) {
	if m.identityTokenFn != nil {
		return m.identityTokenFn(ctx, audience)
	}
	return "id-" + audience, nil
}

func (m *fakeMetadata) AccessToken(ctx context.Context) (string, error) {
	if m.accessTokenFn != nil {
		return m.accessTokenFn(ctx)
	}
	return "access-1", nil
}

func (m *fakeMetadata) InstanceIdentity(ctx context.Context) (InstanceIdentity, error) {
	if m.identityFn != nil {
		return m.identityFn(ctx)
	}
	return InstanceIdentity{InstanceID: "4242", InstanceName: "octogee-gw-b-x", Zone: "us-central1-a"}, nil
}

func (m *fakeMetadata) Attribute(ctx context.Context, key string) (*string, error) {
	if m.attributeFn != nil {
		return m.attributeFn(ctx, key)
	}
	return nil, nil
}

func (m *fakeMetadata) Preempted(ctx context.Context, waitForChange bool) (bool, error) {
	if m.preemptedFn != nil {
		return m.preemptedFn(ctx, waitForChange)
	}
	return false, nil
}

type recordedLog struct {
	msg    string
	fields LogContext
}

type logCapture struct {
	mu      sync.Mutex
	entries []recordedLog
}

func (c *logCapture) fn() LogFn {
	return func(msg string, fields ...LogContext) {
		c.mu.Lock()
		defer c.mu.Unlock()
		var f LogContext
		if len(fields) > 0 {
			f = fields[0]
		}
		c.entries = append(c.entries, recordedLog{msg: msg, fields: f})
	}
}

func (c *logCapture) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if containsSub(e.msg, sub) {
			return true
		}
	}
	return false
}

func (c *logCapture) matching(sub string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.entries {
		if containsSub(e.msg, sub) {
			out = append(out, e.msg)
		}
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

type atomicClock struct {
	v atomic.Int64
}

func newAtomicClock(initial int64) *atomicClock {
	c := &atomicClock{}
	c.v.Store(initial)
	return c
}

func (c *atomicClock) Now() int64      { return c.v.Load() }
func (c *atomicClock) Add(delta int64) { c.v.Add(delta) }
func (c *atomicClock) Set(val int64)   { c.v.Store(val) }
