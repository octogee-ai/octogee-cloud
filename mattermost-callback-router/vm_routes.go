package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func isValidVMAddress(ip string) bool {
	if len(ip) == 0 {
		return false
	}
	for i := 0; i < len(ip); i++ {
		b := ip[i]
		isHex := (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
		if !isHex && b != '.' && b != ':' {
			return false
		}
	}
	return true
}

func parseVmRoutes(data []byte) (map[string]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, errors.New("vm routes file must be a JSON object of gatewayId -> internal IP")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("vm routes file must be a JSON object of gatewayId -> internal IP")
	}
	routes := make(map[string]string, len(raw))
	for gatewayID, value := range raw {
		if !isValidGatewayID(gatewayID) {
			return nil, fmt.Errorf("vm routes: invalid gateway id %s", gatewayID)
		}
		ip, ok := value.(string)
		if !ok || !isValidVMAddress(ip) {
			return nil, fmt.Errorf("vm routes: invalid address for %s", gatewayID)
		}
		routes[gatewayID] = ip
	}
	return routes, nil
}

type vmRoutesResolver struct {
	filePath    string
	edgePort    int
	readFile    func(string) ([]byte, error)
	mtimeOf     func(string) (time.Time, bool)
	logWarn     func(string, map[string]any)
	logInfo     func(string, map[string]any)
	mu          sync.Mutex
	initialized bool
	hasFile     bool
	loadedMtime time.Time
	routes      map[string]string
}

func newVmRoutesResolver(
	filePath string,
	edgePort int,
	logWarn func(string, map[string]any),
	logInfo func(string, map[string]any),
) *vmRoutesResolver {
	return &vmRoutesResolver{
		filePath: filePath,
		edgePort: edgePort,
		readFile: os.ReadFile,
		mtimeOf: func(path string) (time.Time, bool) {
			info, err := os.Stat(path)
			if err != nil {
				return time.Time{}, false
			}
			return info.ModTime(), true
		},
		logWarn: logWarn,
		logInfo: logInfo,
		routes:  make(map[string]string),
	}
}

func (r *vmRoutesResolver) load() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()

	mtime, exists := r.mtimeOf(r.filePath)
	if r.initialized && exists == r.hasFile && (!exists || mtime.Equal(r.loadedMtime)) {
		return r.routes
	}
	if !exists {
		r.initialized = true
		r.hasFile = false
		r.loadedMtime = time.Time{}
		r.routes = make(map[string]string)
		return r.routes
	}
	data, err := r.readFile(r.filePath)
	if err != nil {
		if r.logWarn != nil {
			r.logWarn("[gateway-router] vm routes unreadable; keeping the previous table", map[string]any{
				"error": err.Error(),
			})
		}
		return r.routes
	}
	loaded, err := parseVmRoutes(data)
	if err != nil {
		if r.logWarn != nil {
			r.logWarn("[gateway-router] vm routes unreadable; keeping the previous table", map[string]any{
				"error": err.Error(),
			})
		}
		return r.routes
	}
	r.routes = loaded
	r.loadedMtime = mtime
	r.hasFile = true
	r.initialized = true
	if r.logInfo != nil {
		r.logInfo("[gateway-router] vm routes loaded", map[string]any{
			"count": len(loaded),
		})
	}
	return r.routes
}

func (r *vmRoutesResolver) resolve(gatewayID string) string {
	ip, ok := r.load()[gatewayID]
	if !ok || ip == "" {
		return ""
	}
	host := ip
	if strings.Contains(ip, ":") {
		host = "[" + ip + "]"
	}
	return "http://" + host + ":" + strconv.Itoa(r.edgePort)
}
