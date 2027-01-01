package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestParseVmRoutesAcceptsObjectAndRejectsInvalid(t *testing.T) {
	routes, err := ParseVmRoutes([]byte(`{"b-x":"172.20.0.9","b-v6":"fd00:0000::9"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if routes["b-x"] != "172.20.0.9" {
		t.Fatalf("expected 172.20.0.9, got %q", routes["b-x"])
	}
	if routes["b-v6"] != "fd00::9" {
		t.Fatalf("expected canonical fd00::9, got %q", routes["b-v6"])
	}

	cases := []struct {
		input string
		want  string
	}{
		{`[]`, "JSON object"},
		{`{"not a gateway id!":"1.2.3.4"}`, "invalid gateway id"},
		{`{"b-x":"evil.example"}`, "invalid address"},
		{`{"b-x":""}`, "invalid address"},
		{`{"b-x":"999.999.999.999"}`, "invalid address"},
		{`{"b-x":"1.2.3"}`, "invalid address"},
		{`{"b-x":"1.2.3.4.5"}`, "invalid address"},
		{`{"b-x":"01.02.03.04"}`, "invalid address"},
		{`{"b-x":":::"}`, "invalid address"},
		{`{"b-x":"1::2::3"}`, "invalid address"},
		{`{"b-x":"..."}`, "invalid address"},
		{`{"b-x":"fe80::1%eth0"}`, "invalid address"},
		{`{"b-x":123}`, "invalid address"},
	}
	for _, tc := range cases {
		_, err := ParseVmRoutes([]byte(tc.input))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("ParseVmRoutes(%s) err = %v, want substring %q", tc.input, err, tc.want)
		}
	}
}

func TestVmRoutesResolverRoutesListedAndCachesByMtime(t *testing.T) {
	type memFile struct {
		text  string
		mtime time.Time
	}
	t1 := time.Unix(1000, 0)
	files := map[string]*memFile{
		"/routes.json": {text: `{"b-x":"172.20.0.9","b-v6":"fd00::9"}`, mtime: t1},
	}
	readCount := 0
	var warns, infos []string
	resolve := NewVmRoutesResolver(VmRoutesOptions{
		FilePath: "/routes.json",
		EdgePort: 3001,
		ReadFile: func(p string) ([]byte, error) {
			readCount++
			f := files[p]
			if f == nil {
				return nil, os.ErrNotExist
			}
			return []byte(f.text), nil
		},
		ModTime: func(p string) (time.Time, bool, error) {
			f := files[p]
			if f == nil {
				return time.Time{}, false, nil
			}
			return f.mtime, true, nil
		},
		Log:     func(msg string, _ map[string]any) { warns = append(warns, msg) },
		LogInfo: func(msg string, _ map[string]any) { infos = append(infos, msg) },
	})

	if got := resolve("b-x"); got != "http://172.20.0.9:3001" {
		t.Fatalf("got %q", got)
	}
	if got := resolve("b-v6"); got != "http://[fd00::9]:3001" {
		t.Fatalf("got %q", got)
	}
	if got := resolve("b-y"); got != "" {
		t.Fatalf("got %q", got)
	}
	if readCount != 1 {
		t.Fatalf("expected 1 read, got %d", readCount)
	}
	if len(warns) != 0 || len(infos) != 1 || infos[0] != "[gateway-router] vm routes loaded" {
		t.Fatalf("unexpected logs warns=%v infos=%v", warns, infos)
	}
}

func TestVmRoutesResolverReloadsEmptiesAndKeepsPreviousOnBadWrite(t *testing.T) {
	type memFile struct {
		text  string
		mtime time.Time
	}
	files := map[string]*memFile{
		"/routes.json": {text: `{"b-x":"172.20.0.9"}`, mtime: time.Unix(1, 0)},
	}
	var warns []string
	resolve := NewVmRoutesResolver(VmRoutesOptions{
		FilePath: "/routes.json",
		EdgePort: 3001,
		ReadFile: func(p string) ([]byte, error) {
			f := files[p]
			if f == nil {
				return nil, errors.New("ENOENT")
			}
			return []byte(f.text), nil
		},
		ModTime: func(p string) (time.Time, bool, error) {
			f := files[p]
			if f == nil {
				return time.Time{}, false, nil
			}
			return f.mtime, true, nil
		},
		Log: func(msg string, _ map[string]any) { warns = append(warns, msg) },
	})

	if got := resolve("b-x"); got != "http://172.20.0.9:3001" {
		t.Fatalf("initial = %q", got)
	}

	files["/routes.json"] = &memFile{text: `{"b-x":"172.20.0.10"}`, mtime: time.Unix(2, 0)}
	if got := resolve("b-x"); got != "http://172.20.0.10:3001" {
		t.Fatalf("reloaded = %q", got)
	}

	files["/routes.json"] = &memFile{text: `{not json`, mtime: time.Unix(3, 0)}
	if got := resolve("b-x"); got != "http://172.20.0.10:3001" {
		t.Fatalf("after corrupt write = %q", got)
	}
	if len(warns) != 1 || warns[0] != "[gateway-router] vm routes unreadable; keeping the previous table" {
		t.Fatalf("expected unreadable warning, got %v", warns)
	}

	delete(files, "/routes.json")
	if got := resolve("b-x"); got != "" {
		t.Fatalf("after delete = %q", got)
	}
}
