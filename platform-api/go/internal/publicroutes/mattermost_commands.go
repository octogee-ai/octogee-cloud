package publicroutes

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/sleepwake"
)

const (
	ControlUICommandTrigger               = "ui"
	ControlUICommandName                  = "control-ui"
	maxCommandBodyBytes                   = 16 * 1024
	maxCommandTokenLength                 = 128
	commandProofWindowMs                  = 30_000
	maxUnsignedCommandsPerClientPerMinute = 300
	maxCommandsPerUserPerMinute           = 6
)

var (
	commandMMIDRe   = regexp.MustCompile(`^[a-z0-9]{26}$`)
	commandSigHexRe = regexp.MustCompile(`(?i)^[a-f0-9]{128}$`)
	commandDigitsRe = regexp.MustCompile(`^\d+$`)
)

type MattermostCommandsStore interface {
	UserGatewaysStore
	FindUserByMattermostUserID(ctx context.Context, mmUserID string) (*platformstate.PlatformUserRecord, error)
}

type MattermostCommandsDeps struct {
	Store                MattermostCommandsStore
	RouterPublicKey      string
	CommandTokenMatches  func(ctx context.Context, teamID, trigger, token string) (bool, error)
	APIPublicURL         string
	SleepWaker           sleepwake.Waker
	GetGatewaySleepState func(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
	Logger               *servicelogger.Logger
	Now                  func() time.Time
}

func ParseEd25519PublicKeyPEM(pemStr string) (ed25519.PublicKey, bool) {
	if !strings.Contains(pemStr, "BEGIN PUBLIC KEY") {
		return nil, false
	}
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, false
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, false
	}
	edPub, ok := pub.(ed25519.PublicKey)
	return edPub, ok
}

func VerifyMattermostCommandRequest(body []byte, command, timestamp, signature, pubKeyPEM string, nowMs int64) bool {
	pubKey, ok := ParseEd25519PublicKeyPEM(pubKeyPEM)
	if !ok {
		return false
	}
	if command != ControlUICommandName {
		return false
	}
	if !commandDigitsRe.MatchString(timestamp) {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || math.Abs(float64(nowMs-ts)) > commandProofWindowMs {
		return false
	}
	if !commandSigHexRe.MatchString(signature) {
		return false
	}
	sigBytes, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	bodySum := sha256.Sum256(body)
	payload := "v1-mattermost-command\n" + command + "\n" + timestamp + "\n" + hex.EncodeToString(bodySum[:])
	return ed25519.Verify(pubKey, []byte(payload), sigBytes)
}

func controlUIRefusalText(kind string) string {
	switch kind {
	case "shared-gateway":
		return "The Control UI is only for isolated gateways. Your agent runs on a shared gateway, so keep working with it here in Mattermost."
	case "not-owner":
		return "The Control UI opens only for the owner of an isolated gateway."
	case "no-gateway":
		return "Your agent is not on a gateway yet, so there is no Control UI to open."
	case "capability-disabled":
		return "The Control UI is turned off for your isolated gateway."
	default:
		return "Your isolated gateway is not ready for the Control UI yet. Run /" + ControlUICommandTrigger + " again in a minute."
	}
}

func NewMattermostCommandsHandler(deps MattermostCommandsDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	apiPublic := strings.TrimRight(strings.TrimSpace(deps.APIPublicURL), "/")
	if apiPublic == "" {
		apiPublic = strings.TrimRight(strings.TrimSpace(os.Getenv("API_PUBLIC_URL")), "/")
	}
	if deps.Logger != nil {
		if _, ok := ParseEd25519PublicKeyPEM(deps.RouterPublicKey); !ok {
			deps.Logger.Warn("[mattermost-commands] AGENT_CONTROL_ROUTER_PUBLIC_KEY is not an Ed25519 public key; every /ui command is refused")
		}
	}

	unsignedPerClient := middleware.NewRateLimiter(maxUnsignedCommandsPerClientPerMinute, time.Minute, nil, deps.Logger)
	perUser := middleware.NewRateLimiter(maxCommandsPerUserPerMinute, time.Minute, nil, deps.Logger)
	getSleepState := deps.GetGatewaySleepState
	if getSleepState == nil && deps.Store != nil {
		if reader, ok := deps.Store.(interface {
			GetGatewaySleepState(ctx context.Context, gatewayID string) (*platformstate.GatewaySleepState, error)
		}); ok {
			getSleepState = reader.GetGatewaySleepState
		}
	}
	wakeSem := make(chan struct{}, 64)
	mux.HandleFunc("POST /control-ui", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxCommandBodyBytes+1))
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-command")
			return
		}
		if len(raw) > maxCommandBodyBytes {
			server.WriteError(w, http.StatusRequestEntityTooLarge, "command-too-large")
			return
		}
		signed := VerifyMattermostCommandRequest(
			raw,
			r.Header.Get("X-Octogee-Mattermost-Command"),
			r.Header.Get("X-Octogee-Mattermost-Command-Timestamp"),
			r.Header.Get("X-Octogee-Mattermost-Command-Signature"),
			deps.RouterPublicKey,
			nowFn().UnixMilli(),
		)
		if !signed {
			if allowed, _, _, _ := unsignedPerClient.Allow(middleware.ClientAddressKey(r)); !allowed {
				server.WriteError(w, http.StatusTooManyRequests, "rate-limited")
				return
			}
			if deps.Logger != nil {
				deps.Logger.Warn("[mattermost-commands] rejected a /ui command without a valid router proof")
			}
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
		if strings.ToLower(strings.TrimSpace(mediaType)) != "application/x-www-form-urlencoded" {
			server.WriteError(w, http.StatusUnsupportedMediaType, "unsupported-media-type")
			return
		}
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid-command")
			return
		}
		token := form.Get("token")
		teamID := form.Get("team_id")
		userID := form.Get("user_id")
		if form.Get("command") != "/"+ControlUICommandTrigger ||
			token == "" || len(token) > maxCommandTokenLength ||
			!commandMMIDRe.MatchString(teamID) || !commandMMIDRe.MatchString(userID) {
			server.WriteError(w, http.StatusBadRequest, "invalid-command")
			return
		}
		if allowed, _, _, _ := perUser.Allow(userID); !allowed {
			server.WriteJSON(w, http.StatusOK, map[string]any{
				"response_type": "ephemeral",
				"text":          "Too many /" + ControlUICommandTrigger + " requests. Try again in a minute.",
			})
			return
		}
		if deps.CommandTokenMatches == nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		matched, err := deps.CommandTokenMatches(r.Context(), teamID, ControlUICommandTrigger, token)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "command_verify_failed")
			return
		}
		if !matched {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}

		user, err := deps.Store.FindUserByMattermostUserID(r.Context(), userID)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "user_lookup_failed")
			return
		}
		if user != nil {
			slug := ""
			if user.Slug != nil {
				slug = *user.Slug
			} else if user.WorkspaceID != nil {
				slug = *user.WorkspaceID
			}
			var ws *platformstate.WorkspaceRecord
			if slug != "" {
				ws, _ = deps.Store.GetWorkspace(r.Context(), slug)
			}
			if ws == nil || ws.MattermostTeamID == nil || *ws.MattermostTeamID != teamID {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		}

		launch := OwnerControlUILaunchResult{Kind: "not-owner"}
		if user != nil {
			launch, err = MintOwnerControlUILaunch(r.Context(), deps.Store, user.UID, apiPublic, nowFn())
			if err != nil {
				server.WriteError(w, http.StatusInternalServerError, "launch_failed")
				return
			}
		}
		if launch.Kind == "launch" {
			if deps.SleepWaker != nil && launch.GatewayID != "" {
				gwID := launch.GatewayID
				if getSleepState == nil {
					deps.SleepWaker.WakeAsync(gwID, sleepwake.ReasonHTTP)
				} else {
					select {
					case wakeSem <- struct{}{}:
						go func() {
							defer func() { <-wakeSem }()
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							wakeGatewayIfSleeping(ctx, deps.SleepWaker, getSleepState, gwID, sleepwake.ReasonHTTP, 0, deps.Logger)
						}()
					default:
						if deps.Logger != nil {
							deps.Logger.Warn("[mattermost-commands] speculative wake concurrency limit reached", servicelogger.Fields{
								"gatewayId": gwID,
							})
						}
					}
				}
			}
			minutes := int(OpenClawControlTicketTTL.Minutes())
			server.WriteJSON(w, http.StatusOK, map[string]any{
				"response_type": "ephemeral",
				"text":          "",
				"attachments": []map[string]any{
					{
						"fallback": "Your one-time Control UI link is ready.",
						"text": "[Open your Control UI](" + launch.LaunchURL + ")\n" +
							"This link works once and expires in " + strconv.Itoa(minutes) + " minutes. Run /" + ControlUICommandTrigger + " again for a new one.",
					},
				},
			})
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"response_type": "ephemeral",
			"text":          controlUIRefusalText(launch.Kind),
		})
	})

	return mux
}
