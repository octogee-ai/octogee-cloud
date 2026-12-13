package hosts

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type HostCall struct {
	Operation string
	Key       string
}

type InjectedFault struct {
	Operation string
	Kind      HostErrorKind
	Times     int
}

type FakeHostCore struct {
	mu       sync.Mutex
	Calls    []HostCall
	Overlaps []HostCall
	faults   []*InjectedFault
	inFlight map[string]int
	delay    time.Duration
}

func NewFakeHostCore() *FakeHostCore {
	return &FakeHostCore{
		inFlight: make(map[string]int),
	}
}

func (c *FakeHostCore) FailNext(operation string, kind HostErrorKind, times int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.faults = append(c.faults, &InjectedFault{Operation: operation, Kind: kind, Times: times})
}

func (c *FakeHostCore) ClearFaults() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.faults = nil
}

func (c *FakeHostCore) SetDelay(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.delay = d
}

func (c *FakeHostCore) call(ctx context.Context, operation, key string, body func() (any, error)) (any, error) {
	c.mu.Lock()
	c.Calls = append(c.Calls, HostCall{Operation: operation, Key: key})
	running := c.inFlight[key]
	if running > 0 {
		c.Overlaps = append(c.Overlaps, HostCall{Operation: operation, Key: key})
	}
	c.inFlight[key] = running + 1
	delay := c.delay
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.inFlight[key]--
		c.mu.Unlock()
	}()

	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, NewHostError(HostErrorTransient, fmt.Sprintf("%s: aborted", operation))
		case <-timer.C:
		}
	}
	if ctx.Err() != nil {
		return nil, NewHostError(HostErrorTransient, fmt.Sprintf("%s: aborted", operation))
	}

	c.mu.Lock()
	var triggered *InjectedFault
	for _, candidate := range c.faults {
		if candidate.Operation == operation && candidate.Times > 0 {
			candidate.Times--
			triggered = candidate
			break
		}
	}
	c.mu.Unlock()

	if triggered != nil {
		return nil, NewHostError(triggered.Kind, fmt.Sprintf("%s: injected %s fault", operation, triggered.Kind))
	}
	return body()
}

var fakeIDCounter atomic.Int64

func nextFakeID(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, fakeIDCounter.Add(1))
}

type FakeChatUser struct {
	ID    string
	Email string
}

type FakeChatTeam struct {
	ID      string
	Members map[string]struct{}
}

type FakeChatChannel struct {
	ID      string
	TeamID  string
	Members map[string]struct{}
}

type FakeChatToken struct {
	OwnerID string
	Token   string
}

type FakeChatHost struct {
	Host     *FakeHostCore
	mu       sync.Mutex
	Users    map[string]FakeChatUser
	Teams    map[string]*FakeChatTeam
	Channels map[string]*FakeChatChannel
	Bots     map[string]string
	Tokens   []FakeChatToken
}

func NewFakeChatHost() *FakeChatHost {
	return &FakeChatHost{
		Host:     NewFakeHostCore(),
		Users:    make(map[string]FakeChatUser),
		Teams:    make(map[string]*FakeChatTeam),
		Channels: make(map[string]*FakeChatChannel),
		Bots:     make(map[string]string),
	}
}

func (h *FakeChatHost) EnsureUser(ctx context.Context, input ChatUserInput) (string, []string, error) {
	res, err := h.Host.call(ctx, "ensureUser", input.Slug, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if existing, ok := h.Users[input.Slug]; ok {
			return existing.ID, nil
		}
		user := FakeChatUser{ID: nextFakeID("chat_user"), Email: input.Email}
		h.Users[input.Slug] = user
		return user.ID, nil
	})
	if err != nil {
		return "", nil, err
	}
	return res.(string), nil, nil
}

func (h *FakeChatHost) EnsureTeam(ctx context.Context, input ChatTeamInput) (string, error) {
	res, err := h.Host.call(ctx, "ensureTeam", input.Slug, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		team, ok := h.Teams[input.Slug]
		if !ok {
			team = &FakeChatTeam{ID: nextFakeID("chat_team"), Members: make(map[string]struct{})}
			h.Teams[input.Slug] = team
		}
		team.Members[input.UserID] = struct{}{}
		return team.ID, nil
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

func (h *FakeChatHost) EnsureChannels(ctx context.Context, input ChatChannelsInput) (types.ChatChannelsOutput, error) {
	res, err := h.Host.call(ctx, "ensureChannels", input.Slug, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		ensure := func(name string) string {
			ch, ok := h.Channels[name]
			if !ok {
				ch = &FakeChatChannel{ID: nextFakeID("chat_channel"), TeamID: input.TeamID, Members: make(map[string]struct{})}
				h.Channels[name] = ch
			}
			ch.Members[input.UserID] = struct{}{}
			return ch.ID
		}
		general := ensure(input.Slug + "-general")
		if input.AgentChannel {
			return types.ChatChannelsOutput{General: general, Agent: ensure(input.Slug + "-agent")}, nil
		}
		return types.ChatChannelsOutput{General: general}, nil
	})
	if err != nil {
		return types.ChatChannelsOutput{}, err
	}
	return res.(types.ChatChannelsOutput), nil
}

func (h *FakeChatHost) EnsureAgentBot(ctx context.Context, input ChatAgentInput) (string, error) {
	res, err := h.Host.call(ctx, "ensureAgentBot", input.Slug, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if botID, ok := h.Bots[input.Slug]; ok {
			return botID, nil
		}
		botID := nextFakeID("chat_bot")
		h.Bots[input.Slug] = botID
		return botID, nil
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

func (h *FakeChatHost) IssueAgentToken(ctx context.Context, botUserID string) (string, error) {
	res, err := h.Host.call(ctx, "issueAgentToken", botUserID, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		tok := nextFakeID("token")
		h.Tokens = append(h.Tokens, FakeChatToken{OwnerID: botUserID, Token: tok})
		return tok, nil
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

func (h *FakeChatHost) IssueUserToken(ctx context.Context, userID string) (string, error) {
	res, err := h.Host.call(ctx, "issueUserToken", userID, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		tok := nextFakeID("token")
		h.Tokens = append(h.Tokens, FakeChatToken{OwnerID: userID, Token: tok})
		return tok, nil
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

type FakeStoredGitKey struct {
	PublicKey string
	Holder    *string
	Unmanaged bool
}

type FakeGitHost struct {
	Host         *FakeHostCore
	mu           sync.Mutex
	Owners       map[string]struct{}
	Repositories map[string]types.GitRepositoryOutput
	Keys         map[string][]FakeStoredGitKey
}

func NewFakeGitHost() *FakeGitHost {
	return &FakeGitHost{
		Host:         NewFakeHostCore(),
		Owners:       make(map[string]struct{}),
		Repositories: make(map[string]types.GitRepositoryOutput),
		Keys:         make(map[string][]FakeStoredGitKey),
	}
}

func (h *FakeGitHost) InitializeSharedSystemConfig(_ context.Context, _ string, _, _ int64) (*string, error) {
	return nil, NewHostError(HostErrorTransient, "Initial Shared config is unavailable")
}

func (h *FakeGitHost) EnsureOwner(ctx context.Context, slug, _ string) (string, error) {
	res, err := h.Host.call(ctx, "ensureOwner", slug, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.Owners[slug] = struct{}{}
		return slug, nil
	})
	if err != nil {
		return "", err
	}
	return res.(string), nil
}

func (h *FakeGitHost) EnsureRepository(ctx context.Context, owner, kind string) (types.GitRepositoryOutput, error) {
	res, err := h.Host.call(ctx, "ensureRepository", owner, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.Owners[owner]; !ok {
			return nil, NewHostError(HostErrorTerminal, fmt.Sprintf("owner %s does not exist", owner))
		}
		name := owner + "-" + kind
		repo, ok := h.Repositories[name]
		if !ok {
			repo = types.GitRepositoryOutput{
				CloneURL: fmt.Sprintf("https://git.invalid/%s/%s.git", owner, name),
				SSHURL:   fmt.Sprintf("ssh://git@git.invalid/%s/%s.git", owner, name),
			}
			h.Repositories[name] = repo
		}
		return repo, nil
	})
	if err != nil {
		return types.GitRepositoryOutput{}, err
	}
	return res.(types.GitRepositoryOutput), nil
}

func (h *FakeGitHost) ListKeys(ctx context.Context, owner string, holders []string) ([]AuthorizedGitKey, error) {
	res, err := h.Host.call(ctx, "listKeys", owner, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		holderSet := make(map[string]struct{}, len(holders))
		for _, holder := range holders {
			holderSet[holder] = struct{}{}
		}
		out := make([]AuthorizedGitKey, 0)
		for _, k := range h.Keys[owner] {
			if k.Unmanaged {
				continue
			}
			var matched *string
			if k.Holder != nil {
				if _, ok := holderSet[*k.Holder]; ok {
					cp := *k.Holder
					matched = &cp
				}
			}
			out = append(out, AuthorizedGitKey{PublicKey: k.PublicKey, Holder: matched})
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return res.([]AuthorizedGitKey), nil
}

func (h *FakeGitHost) RegisterKey(ctx context.Context, owner, publicKey, holder string) error {
	_, err := h.Host.call(ctx, "registerKey", owner, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		identity := giteanaming.PublicKeyIdentity(publicKey)
		same := func(k FakeStoredGitKey) bool {
			return giteanaming.PublicKeyIdentity(k.PublicKey) == identity
		}
		owned := h.Keys[owner]
		for otherOwner, keys := range h.Keys {
			if otherOwner == owner {
				continue
			}
			for _, k := range keys {
				if same(k) {
					return nil, NewHostErrorWithCode(HostErrorTerminal, HostErrorKeyHeldElsewhere,
						"register git key: 422 from git host: key content has been used as non-deploy key", nil)
				}
			}
		}
		for _, k := range owned {
			if same(k) && k.Unmanaged {
				return nil, NewHostErrorWithCode(HostErrorTerminal, HostErrorKeyHeldElsewhere,
					"register git key: 422 from git host: key content has been used as non-deploy key", nil)
			}
		}
		var next []FakeStoredGitKey
		hasSame := false
		for _, k := range owned {
			if !same(k) || (k.Holder != nil && *k.Holder == holder) {
				if same(k) {
					hasSame = true
				}
				next = append(next, k)
			}
		}
		if !hasSame {
			cp := holder
			next = append(next, FakeStoredGitKey{PublicKey: publicKey, Holder: &cp})
		}
		h.Keys[owner] = next
		return nil, nil
	})
	return err
}

func (h *FakeGitHost) ReleaseKey(ctx context.Context, owner, publicKey, holder string) error {
	_, err := h.Host.call(ctx, "releaseKey", owner, func() (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		identity := giteanaming.PublicKeyIdentity(publicKey)
		var next []FakeStoredGitKey
		for _, k := range h.Keys[owner] {
			if giteanaming.PublicKeyIdentity(k.PublicKey) == identity && k.Holder != nil && *k.Holder == holder && !k.Unmanaged {
				continue
			}
			next = append(next, k)
		}
		h.Keys[owner] = next
		return nil, nil
	})
	return err
}

func HostsFromConfig(cfg config.HostAdapterConfig, log *logger.Logger, httpClient *http.Client) (ChatHost, GitHost) {
	if cfg.Kind == "fake" {
		chat := NewFakeChatHost()
		git := NewFakeGitHost()
		delay := time.Duration(cfg.DelayMs) * time.Millisecond
		chat.Host.SetDelay(delay)
		git.Host.SetDelay(delay)
		for owner, keys := range cfg.GitKeys {
			git.Owners[owner] = struct{}{}
			list := make([]FakeStoredGitKey, len(keys))
			for i, k := range keys {
				var holderCopy *string
				if k.Holder != nil {
					h := *k.Holder
					holderCopy = &h
				}
				list[i] = FakeStoredGitKey{PublicKey: k.PublicKey, Holder: holderCopy}
			}
			git.Keys[owner] = list
		}
		return chat, git
	}
	s := cfg.Real
	chat := NewMattermostChatHost(MattermostConfig{
		BaseURL:           s.ChatHostURL,
		AdminToken:        s.ChatHostAdminToken,
		AdminUserID:       s.ChatHostAdminUserID,
		ControlCommandURL: s.ChatControlCommandURL,
		Log:               log,
		HTTPClient:        httpClient,
	})
	git := NewGiteaGitHost(GiteaConfig{
		APIBaseURL: s.GitHostURL + "/api/v1",
		AdminToken: s.GitHostAdminToken,
		Log:        log,
		HTTPClient: httpClient,
	})
	return chat, git
}
