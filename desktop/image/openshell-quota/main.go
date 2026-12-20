// Apply host limits before the pinned OpenShell driver creates Docker containers.
// The sole client is the trusted driver. This socket is as privileged as Docker.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	slice     = "octosandboxes.slice"
	docker    = "/run/docker.sock"
	maxCreate = 4 << 20
)

type object map[string]json.RawMessage

func limit(h object, key string, ceiling int64) error {
	var v int64
	if raw, ok := h[key]; ok {
		if json.Unmarshal(raw, &v) != nil || v < 0 || v > ceiling {
			return fmt.Errorf("invalid or excessive %s", key)
		}
	}
	if v == 0 {
		v = ceiling
	}
	h[key] = json.RawMessage(strconv.FormatInt(v, 10))
	return nil
}

func boundedCreate(data []byte) ([]byte, error) {
	var req, host object
	if json.Unmarshal(data, &req) != nil || req == nil {
		return nil, errors.New("invalid create")
	}
	if raw, ok := req["HostConfig"]; ok && json.Unmarshal(raw, &host) != nil {
		return nil, errors.New("invalid HostConfig")
	}
	if host == nil {
		host = object{}
	}
	// Only the canonical Docker field spellings emitted by the driver are supported.
	for key := range req {
		if strings.EqualFold(key, "HostConfig") && key != "HostConfig" {
			return nil, errors.New("ambiguous HostConfig")
		}
	}
	for key := range host {
		for _, field := range []string{"NanoCpus", "Memory", "MemorySwap", "PidsLimit", "CgroupParent", "CpuQuota", "CpuPeriod"} {
			if strings.EqualFold(key, field) && field != key {
				return nil, errors.New("ambiguous resource field")
			}
		}
	}
	// The driver uses NanoCpus exclusively. Docker rejects a simultaneous
	// period or quota, so fail early on conflicting CPU controls.
	for key, ceiling := range map[string]int64{
		"CpuQuota": 0, "CpuPeriod": 0,
		"Memory": 1 << 30, "NanoCpus": 1_000_000_000, "PidsLimit": 2048,
	} {
		if err := limit(host, key, ceiling); err != nil {
			return nil, err
		}
	}
	// On Docker, memory+swap equal to memory turns swap off.
	host["MemorySwap"] = host["Memory"]
	host["CgroupParent"], _ = json.Marshal(slice)
	raw, err := json.Marshal(host)
	if err != nil {
		return nil, err
	}
	req["HostConfig"] = raw
	return json.Marshal(req)
}

func checkSlice(dir fs.FS) error {
	for file, want := range map[string]string{
		"cpu.max": "200000 100000", "memory.max": "4294967296", "memory.swap.max": "0", "pids.max": "4096",
	} {
		b, err := fs.ReadFile(dir, file)
		if err != nil || strings.TrimSpace(string(b)) != want {
			return fmt.Errorf("unexpected slice %s", file)
		}
	}
	return nil
}

func checkEngine(t http.RoundTripper) error {
	client := http.Client{Transport: t, Timeout: 8 * time.Second}
	res, err := client.Get("http://docker/info")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var info struct {
		CgroupDriver, CgroupVersion                    string
		MemoryLimit, SwapLimit, CpuCfsQuota, PidsLimit bool
	}
	if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&info) != nil ||
		info.CgroupDriver != "systemd" || info.CgroupVersion != "2" ||
		!info.MemoryLimit || !info.SwapLimit || !info.CpuCfsQuota || !info.PidsLimit {
		return errors.New("required Docker cgroup controls unavailable")
	}
	return nil
}

var version = regexp.MustCompile("^/v[0-9]+[.][0-9]+/")

func handler(stateDir string, next http.Handler, check func([]byte) error) http.Handler {
	var creates sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := version.ReplaceAllString(r.URL.Path, "/")
		if strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/update") {
			http.Error(w, "container updates disabled", http.StatusForbidden)
			return
		}
		if path == "/containers/create" {
			if r.Method != http.MethodPost || r.Header.Get("Content-Encoding") != "" {
				http.Error(w, "unsupported create", http.StatusBadRequest)
				return
			}
			b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCreate))
			r.Body.Close()
			if err != nil {
				http.Error(w, "invalid create body", http.StatusBadRequest)
				return
			}
			data, err := boundedCreate(b)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Serialize the inventory read through Docker's create response.
			// Never hold this lock for wait streams, stop, or removal.
			creates.Lock()
			defer creates.Unlock()
			if r.Context().Err() != nil {
				return
			}
			if err := check(data); err != nil {
				if errors.Is(err, errCapacity) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"message":"OpenShell worker capacity reached"}`)
					return
				}
				log.Print(err)
				http.Error(w, "quota controls unavailable", http.StatusServiceUnavailable)
				return
			}
			path, err := beginCreate(stateDir, data)
			if err != nil {
				log.Print(err)
				http.Error(w, "quota reconciliation required", http.StatusServiceUnavailable)
				return
			}
			if path != "" {
				reply := &createReply{ResponseWriter: w}
				defer reply.finish(path)
				w = reply
			}
			// A client disconnect must not release the admission lock while
			// Docker is still committing the container. Match the driver timeout.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 120*time.Second)
			defer cancel()
			r = r.WithContext(ctx)
			r.Body = io.NopCloser(bytes.NewReader(data))
			r.ContentLength = int64(len(data))
			r.Header.Del("Content-Length")
			r.TransferEncoding = nil
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", docker)
	}, IdleConnTimeout: 60 * time.Second}
	check := func() error {
		if err := checkSlice(os.DirFS("/sys/fs/cgroup/" + slice)); err != nil {
			return err
		}
		return checkEngine(transport)
	}
	if err := check(); err != nil {
		log.Fatal(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "check" {
		return
	}

	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		log.Fatal("requires systemd socket activation")
	}
	fd := os.NewFile(3, "driver")
	ln, err := net.FileListener(fd)
	if err != nil {
		log.Fatal(err)
	}
	fd.Close()
	if ln.Addr().Network() != "unix" {
		log.Fatal("requires a Unix socket")
	}
	proxy := &httputil.ReverseProxy{Transport: transport, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.Out.URL.Scheme = "http"
		pr.Out.URL.Host = "docker"
		pr.Out.Host = "docker"
	}}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		Handler: handler("/var/lib/octo-openshell-quota", proxy, func(data []byte) error {
			if err := check(); err != nil {
				return err
			}
			return capacity(data, transport, freeStorage)
		}),
	}
	log.Fatal(server.Serve(ln))
}
