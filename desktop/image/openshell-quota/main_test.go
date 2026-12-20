package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCreate(t *testing.T) {
	for _, tc := range []struct {
		path, body     string
		cpu, mem, pids int64
	}{
		{"/containers/create", `{"Image":"test"}`, 1e9, 1 << 30, 2048},
		{"/v1.47/containers/create?name=worker", `{"Image":"test","HostConfig":{"NetworkMode":"none","Memory":0,"NanoCpus":null}}`, 1e9, 1 << 30, 2048},
		{"/containers/create", `{"Image":"test","HostConfig":{"Memory":536870912,"NanoCpus":500000000,"PidsLimit":128}}`, 5e8, 1 << 29, 128},
	} {
		checked := false
		h := handler(t.TempDir(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !checked || r.URL.RequestURI() != tc.path {
				t.Fatal("missing check or altered route")
			}
			b, err := io.ReadAll(r.Body)
			if err != nil || int64(len(b)) != r.ContentLength {
				t.Fatal("wrong length")
			}
			var got struct {
				Image      string
				HostConfig struct {
					NanoCpus, Memory, MemorySwap, PidsLimit int64
					CgroupParent, NetworkMode               string
				}
			}
			if err = json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			c := got.HostConfig
			if got.Image != "test" || c.NanoCpus != tc.cpu || c.Memory != tc.mem || c.MemorySwap != tc.mem || c.PidsLimit != tc.pids || c.CgroupParent != slice || strings.Contains(tc.body, "none") && c.NetworkMode != "none" {
				t.Errorf("wrong create %s", b)
			}
			w.WriteHeader(201)
		}), func([]byte) error { checked = true; return nil })
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
		if w.Code != 201 {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestRejectBeforeDocker(t *testing.T) {
	h := handler(t.TempDir(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unexpected call to Docker") }), func([]byte) error { return errors.New("missing budget") })
	for _, data := range []string{`null`, `{`, `{"hostconfig":{}}`, `{"HostConfig":{"Memory":-1}}`, `{"HostConfig":{"NanoCpus":1000000001}}`, `{"HostConfig":{"PidsLimit":2049}}`, `{"HostConfig":{"Memory":2147483648}}`, `{"HostConfig":{"CpuQuota":4000}}`, strings.Repeat(" ", maxCreate+1)} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1.45/containers/create", strings.NewReader(data)))
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	for path, status := range map[string]int{"/containers/create": 503, "/v1.47/containers/fixture/update": 403} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader("{}")))
		if w.Code != status {
			t.Fatal(w.Code)
		}
	}
}

func TestSlice(t *testing.T) {
	d := fstest.MapFS{}
	for k, v := range map[string]string{"cpu.max": "200000 100000", "memory.max": "4294967296", "memory.swap.max": "0", "pids.max": "4096"} {
		d[k] = &fstest.MapFile{Data: []byte(v + "\n")}
	}
	if err := checkSlice(d); err != nil {
		t.Fatal(err)
	}
	d["memory.max"].Data = []byte("max")
	if checkSlice(d) == nil {
		t.Fatal("accepted unlimited slice")
	}
	delete(d, "memory.max")
	if checkSlice(d) == nil {
		t.Fatal("accepted missing control")
	}
}

type infoResponse string

func (info infoResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != "/info" || r.Method != "GET" {
		return nil, errors.New("wrong route")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(info)))}, nil
}

func TestEngine(t *testing.T) {
	const info = `{"CgroupDriver":"systemd","CgroupVersion":"2","MemoryLimit":true,"SwapLimit":true,"CpuCfsQuota":true,"PidsLimit":true}`
	if err := checkEngine(infoResponse(info)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"systemd", "CgroupVersion", "MemoryLimit", "SwapLimit", "CpuCfsQuota", "PidsLimit"} {
		if checkEngine(infoResponse(strings.Replace(info, key, "missing", 1))) == nil {
			t.Errorf("accepted missing %s", key)
		}
	}
}
