package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func fixture(id, name string) workload {
	return workload{ID: id, Labels: map[string]string{ownerKey: "openshell", roleKey: "sandbox", sandboxKey: "s-" + id, workspaceKey: name}}
}

func available(string) (storage, error) { return storage{minFreeBytes, minFreeInodes, false}, nil }

type inventory func() string

func (f inventory) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	if r.Method != "GET" || r.URL.Path != "/containers/json" || q.Get("all") != "1" || q.Get("filters") != `{"label":["openshell.ai/managed-by=openshell","openshell.ai/isolation-role=sandbox"]}` {
		return nil, fmt.Errorf("unexpected inventory request %s", r.URL)
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(f()))}, nil
}

func TestCapacity(t *testing.T) {
	proposed, _ := json.Marshal(fixture("new", "A"))
	for _, tc := range []struct {
		names  string
		denied bool
	}{
		{"", false}, {"AB", false}, {"ABB", false}, {"AA", true}, {"BCDE", true},
	} {
		current := []workload{}
		for i, n := range tc.names {
			current = append(current, fixture(fmt.Sprint(i), string(n)))
		}
		list, _ := json.Marshal(current)
		err := capacity(proposed, inventory(func() string { return string(list) }), available)
		if tc.denied && !errors.Is(err, errCapacity) || !tc.denied && err != nil {
			t.Fatalf("%q: %v", tc.names, err)
		}
	}
	for _, bad := range []string{"null", "[", "[{}]", `[{"Id":"x","Labels":{"openshell.ai/isolation-role":"sandbox"}}]`, "[]x"} {
		if capacity(proposed, inventory(func() string { return bad }), available) == nil {
			t.Fatal("accepted incomplete inventory")
		}
	}
	empty := inventory(func() string { return "[]" })
	if capacity([]byte(`{"Labels":{"openshell.ai/isolation-role":"sandbox"}}`), empty, available) == nil {
		t.Fatal("missing workspace")
	}
	for _, dir := range []string{"/var/lib/docker", "/var/lib/containerd"} {
		for _, low := range []storage{{minFreeBytes - 1, minFreeInodes, false}, {minFreeBytes, minFreeInodes - 1, false}} {
			if !errors.Is(capacity(proposed, empty, func(path string) (storage, error) {
				if path == dir {
					return low, nil
				}
				return available(path)
			}), errCapacity) {
				t.Fatal("missing disk reserve", dir, low)
			}
		}
	}
	unavailable := func(string) (storage, error) { return storage{}, errors.New("statfs failed") }
	if capacity(proposed, empty, unavailable) == nil {
		t.Fatal("accepted unavailable storage")
	}
	if err := capacity([]byte(`{"Labels":{"openshell.ai/isolation-role":"supervisor","openshell.ai/managed-by":"openshell"}}`), empty, unavailable); err != nil {
		t.Fatal("blocked recovery", err)
	}
}

func TestConcurrentCreates(t *testing.T) {
	var mu sync.Mutex
	items := []workload{}
	inv := inventory(func() string {
		mu.Lock()
		defer mu.Unlock()
		result, _ := json.Marshal(items)
		return string(result)
	})
	h := handler(t.TempDir(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var item workload
		if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		items = append(items, item)
		mu.Unlock()
		w.WriteHeader(201)
	}), func(data []byte) error { return capacity(data, inv, available) })
	codes := make(chan int, 12)
	for i := 0; i < cap(codes); i++ {
		go func() {
			data, _ := json.Marshal(fixture(fmt.Sprint(i), "A"))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1.47/containers/create", strings.NewReader(string(data))))
			codes <- w.Code
		}()
	}
	counts := map[int]int{}
	for i := 0; i < cap(codes); i++ {
		counts[<-codes]++
	}
	if counts[201] != 2 || counts[429] != 10 {
		t.Fatal(counts)
	}
}

func TestDriverRoles(t *testing.T) {
	for _, input := range []string{
		`{"Labels":{"openshell.ai/managed-by":"openshell"}}`,
		`{"Labels":{"openshell.ai/isolation-role":"other"}}`,
		`{"Labels":{"openshell.ai/isolation-role":"identity","openshell.ai/managed-by":"openshell","openshell.ai/sandbox-workspace":"tenant"}}`,
	} {
		if capacity([]byte(input), nil, available) == nil {
			t.Error("accepted unknown role")
		}
	}
	if err := capacity([]byte(`{"Image":"extractor"}`), nil, available); err != nil {
		t.Fatal(err)
	}
}

func TestCreateWaitsForDockerAfterClientCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := handler(t.TempDir(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		if r.Context().Err() != nil {
			t.Fatal("client canceled Docker request")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing Docker timeout")
		}
		w.WriteHeader(http.StatusCreated)
	}), func([]byte) error { return nil })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/containers/create", strings.NewReader("{}")).WithContext(ctx))
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code)
	}
}

func TestBuilderFilesystem(t *testing.T) {
	stat := syscall.Statfs_t{Bsize: 4096, Blocks: 2 << 20, Bavail: 1 << 20}
	if _, err := filesystemStorage(stat); err == nil {
		t.Fatal("accepted unknown missing inode counters")
	}
	stat.Type = 0x9123683e
	proposed, _ := json.Marshal(fixture("new", "A"))
	inv := inventory(func() string { return "[]" })
	free := func(string) (storage, error) { return filesystemStorage(stat) }
	if err := capacity(proposed, inv, free); err != nil {
		t.Fatal(err)
	}
	stat.Bavail--
	if err := capacity(proposed, inv, free); !errors.Is(err, errCapacity) {
		t.Fatal("missing byte check on Builder", err)
	}
	stat.Bavail++
	stat.Ffree = 1
	if _, err := filesystemStorage(stat); err == nil {
		t.Fatal("accepted inconsistent inode counters")
	}
	stat.Files = 100000
	if err := capacity(proposed, inv, free); !errors.Is(err, errCapacity) {
		t.Fatal("ignored reported inode limit", err)
	}
}
