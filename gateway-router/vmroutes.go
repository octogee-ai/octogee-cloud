package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

func ParseVmRoutes(data []byte) (map[string]string, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("vm routes file must be a JSON object of gatewayId -> internal IP")
	}
	var raw map[string]any
	if err := json.Unmarshal(trimmed, &raw); err != nil || raw == nil {
		return nil, errors.New("vm routes file must be a JSON object of gatewayId -> internal IP")
	}
	routes := make(map[string]string, len(raw))
	for gatewayID, value := range raw {
		if !IsValidGatewayID(gatewayID) {
			return nil, fmt.Errorf("vm routes: invalid gateway id %s", gatewayID)
		}
		ip, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("vm routes: invalid address for %s", gatewayID)
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("vm routes: invalid address for %s", gatewayID)
		}
		routes[gatewayID] = addr.String()
	}
	return routes, nil
}

type VmRoutesOptions struct {
	FilePath string
	EdgePort int
	ReadFile func(string) ([]byte, error)
	ModTime  func(string) (time.Time, bool, error)
	Log      LogFunc
	LogInfo  LogFunc
}

func NewVmRoutesResolver(opts VmRoutesOptions) func(string) string {
	readFile := opts.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	modTimeOf := opts.ModTime
	if modTimeOf == nil {
		modTimeOf = func(path string) (time.Time, bool, error) {
			info, err := os.Stat(path)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return time.Time{}, false, nil
				}
				return time.Time{}, false, err
			}
			return info.ModTime(), true, nil
		}
	}

	var (
		mu          sync.Mutex
		hasLoaded   bool
		loadedMtime time.Time
		routes      map[string]string
	)

	load := func() map[string]string {
		mu.Lock()
		defer mu.Unlock()

		mtime, exists, err := modTimeOf(opts.FilePath)
		if err != nil {
			if opts.Log != nil {
				opts.Log("[gateway-router] vm routes unreadable; keeping the previous table", map[string]any{
					"error": err.Error(),
				})
			}
			return routes
		}
		if !exists {
			hasLoaded = false
			loadedMtime = time.Time{}
			routes = nil
			return nil
		}
		if hasLoaded && mtime.Equal(loadedMtime) {
			return routes
		}

		data, err := readFile(opts.FilePath)
		if err != nil {
			if opts.Log != nil {
				opts.Log("[gateway-router] vm routes unreadable; keeping the previous table", map[string]any{
					"error": err.Error(),
				})
			}
			return routes
		}
		parsed, err := ParseVmRoutes(data)
		if err != nil {
			if opts.Log != nil {
				opts.Log("[gateway-router] vm routes unreadable; keeping the previous table", map[string]any{
					"error": err.Error(),
				})
			}
			return routes
		}
		routes = parsed
		loadedMtime = mtime
		hasLoaded = true
		if opts.LogInfo != nil {
			opts.LogInfo("[gateway-router] vm routes loaded", map[string]any{
				"count": len(routes),
			})
		}
		return routes
	}

	return func(gatewayID string) string {
		table := load()
		ip := table[gatewayID]
		if ip == "" {
			return ""
		}
		host := ip
		if strings.Contains(ip, ":") {
			host = "[" + ip + "]"
		}
		return fmt.Sprintf("http://%s:%d", host, opts.EdgePort)
	}
}
