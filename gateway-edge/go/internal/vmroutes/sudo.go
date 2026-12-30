package vmroutes

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
)

const (
	SudoGrantSocketPath = "/run/octogee-stepup/grant.sock"
	sudoGrantTimeout    = 10 * time.Second
	maxSudoTokenBytes   = 32 * 1024
	maxSudoAnswerBytes  = 4096
)

type SudoRouterOptions struct {
	SocketPath    string
	Timeout       time.Duration
	Getenv        func(string) string
	ResolveAccess AdminAccessResolver
	AuthMW        func(http.Handler) http.Handler
	Log           func(msg string, meta map[string]any)
}

type VMSudoRouter struct {
	opts SudoRouterOptions
}

type sudoGrantAnswer struct {
	Error        string `json:"error"`
	Passwordless *bool  `json:"passwordless"`
	GrantedUntil *int64 `json:"grantedUntil"`
}

func NewVMSudoRouter(opts SudoRouterOptions) *VMSudoRouter {
	if opts.Timeout <= 0 {
		opts.Timeout = sudoGrantTimeout
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.ResolveAccess == nil {
		opts.ResolveAccess = DefaultAdminAccessResolver(NativeAdminAccessOptions{Getenv: opts.Getenv})
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	return &VMSudoRouter{opts: opts}
}

func (sr *VMSudoRouter) Handler(gatewayIDFn func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var serve func(http.ResponseWriter, *http.Request, string)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sudo":
			serve = sr.serveStatus
		case r.Method == http.MethodPost && r.URL.Path == "/sudo/authorize":
			serve = sr.serveAuthorize
		default:
			http.NotFound(w, r)
			return
		}
		gatewayID := ""
		if gatewayIDFn != nil {
			gatewayID = gatewayIDFn(r)
		}
		var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorization, ok := vmControlAuthorization{
				available:     IsGatewayVM(sr.opts.Getenv),
				getenv:        sr.opts.Getenv,
				resolveAccess: sr.opts.ResolveAccess,
				log:           sr.opts.Log,
				failureLog:    "VM sudo access check failed",
				failureCode:   "sudo_unavailable",
			}.authorize(w, r, gatewayID)
			if ok {
				serve(w, r, authorization)
			}
		})
		if sr.opts.AuthMW != nil {
			handler = sr.opts.AuthMW(handler)
		}
		w.Header().Set("Cache-Control", "no-store")
		handler.ServeHTTP(w, r)
	})
}

func (sr *VMSudoRouter) serveStatus(w http.ResponseWriter, r *http.Request, _ string) {
	answer, ok := sr.askGrantService(w, r, "STATUS")
	if !ok {
		return
	}
	if answer.Passwordless == nil || answer.GrantedUntil == nil {
		sr.unavailable(w, errors.New("incomplete status answer"))
		return
	}
	var grantedUntilMs *int64
	if *answer.GrantedUntil > 0 {
		ms := *answer.GrantedUntil * 1000
		grantedUntilMs = &ms
	}
	writeJSONNoStore(w, http.StatusOK, map[string]any{
		"passwordless":   *answer.Passwordless,
		"grantedUntilMs": grantedUntilMs,
	})
}

func (sr *VMSudoRouter) serveAuthorize(w http.ResponseWriter, r *http.Request, authorization string) {
	token, bearer := strings.CutPrefix(authorization, "Bearer ")
	if !bearer || token == "" || len(token) > maxSudoTokenBytes || strings.ContainsFunc(token, unicode.IsSpace) {
		writeJSONNoStore(w, http.StatusBadRequest, map[string]string{"error": "invalid_token"})
		return
	}
	answer, ok := sr.askGrantService(w, r, "AUTHORIZE "+token)
	if !ok {
		return
	}
	if answer.GrantedUntil == nil || *answer.GrantedUntil <= 0 {
		sr.unavailable(w, errors.New("incomplete authorize answer"))
		return
	}
	writeJSONNoStore(w, http.StatusOK, map[string]int64{"grantedUntilMs": *answer.GrantedUntil * 1000})
}

func (sr *VMSudoRouter) askGrantService(w http.ResponseWriter, r *http.Request, request string) (sudoGrantAnswer, bool) {
	answer, err := sr.exchange(r.Context(), request)
	if err != nil {
		sr.unavailable(w, err)
		return sudoGrantAnswer{}, false
	}
	switch answer.Error {
	case "":
		return answer, true
	case "sign_in_not_recent":
		writeJSONNoStore(w, http.StatusForbidden, map[string]string{"error": "sign_in_not_recent"})
	case "not_authorized":
		writeJSONNoStore(w, http.StatusForbidden, map[string]string{"error": "not_authorized"})
	case "invalid_token":
		writeJSONNoStore(w, http.StatusBadRequest, map[string]string{"error": "invalid_token"})
	default:
		sr.unavailable(w, errors.New("grant service could not answer"))
	}
	return sudoGrantAnswer{}, false
}

func (sr *VMSudoRouter) unavailable(w http.ResponseWriter, err error) {
	if !errors.Is(err, fs.ErrNotExist) {
		sr.opts.Log("VM sudo request failed", map[string]any{"error": err.Error()})
	}
	writeJSONNoStore(w, http.StatusServiceUnavailable, map[string]string{"error": "sudo_unavailable"})
}

func (sr *VMSudoRouter) exchange(ctx context.Context, request string) (sudoGrantAnswer, error) {
	deadline := time.Now().Add(sr.opts.Timeout)
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "unix", sr.opts.SocketPath)
	if err != nil {
		return sudoGrantAnswer{}, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return sudoGrantAnswer{}, err
	}
	if _, err := io.WriteString(conn, request+"\n"); err != nil {
		return sudoGrantAnswer{}, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, maxSudoAnswerBytes)).ReadBytes('\n')
	if err != nil {
		return sudoGrantAnswer{}, err
	}
	var answer sudoGrantAnswer
	if err := json.Unmarshal(line, &answer); err != nil {
		return sudoGrantAnswer{}, errors.New("malformed grant service answer")
	}
	return answer, nil
}
