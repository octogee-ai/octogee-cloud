package chatproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const chatActivityIdleTimeout = 3 * time.Minute

var mountedSlugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type ChatActivityAgents interface {
	Add(agentMMUserID, token string)
	Remove(agentMMUserID string)
	NeedsIdentity(agentMMUserID string) bool
}

type ChatActivityIdentity struct {
	MMUserID string
	Token    string
}

type ChatActivityReconciler struct {
	UsersDir   string
	ConfigPath string
	Resolve    func(ctx context.Context, agentID string) (ChatActivityIdentity, bool, error)
	Agents     ChatActivityAgents
	Log        func(level, message string)

	tracked map[string]string
}

func (b *HTTPRuntimeBroker) ResolveChatActivityIdentity(ctx context.Context, agentID string) (ChatActivityIdentity, bool, error) {
	identity, err := b.activityRecord(ctx, "agent-identity", fields{"agentId": agentID}, "identity")
	if err != nil || identity == nil {
		return ChatActivityIdentity{}, false, err
	}
	return ChatActivityIdentity{MMUserID: field(identity, "coachMmUserId"), Token: field(identity, "coachToken")}, true, nil
}

func (r *ChatActivityReconciler) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		r.Reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *ChatActivityReconciler) Reconcile(ctx context.Context) {
	slugs, ok := WiredDefaultAgentSlugs(r.UsersDir, r.ConfigPath)
	if !ok {
		return
	}
	next := make(map[string]string, len(slugs))
	for _, slug := range slugs {
		current, tracked := r.tracked[slug]
		if tracked && !r.Agents.NeedsIdentity(current) {
			next[slug] = current
			continue
		}
		identity, found, err := r.Resolve(ctx, "octogee-"+slug+"-coach")
		if err != nil {
			r.Log("warn", fmt.Sprintf("[default-agent-notifications] defaultAgent discovery failed for %s: %v", slug, err))
			if tracked {
				next[slug] = current
			}
			continue
		}
		if !found || identity.MMUserID == "" || identity.Token == "" {
			continue
		}
		next[slug] = identity.MMUserID
		r.Agents.Add(identity.MMUserID, identity.Token)
	}
	kept := make(map[string]bool, len(next))
	for _, mmUserID := range next {
		kept[mmUserID] = true
	}
	for _, mmUserID := range r.tracked {
		if !kept[mmUserID] {
			r.Agents.Remove(mmUserID)
		}
	}
	r.tracked = next
}

func WiredDefaultAgentSlugs(usersDir, configPath string) ([]string, bool) {
	entries, err := os.ReadDir(usersDir)
	if err != nil {
		return nil, false
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, false
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil {
		return nil, false
	}
	agents, _ := config["agents"].(map[string]any)
	channels, _ := config["channels"].(map[string]any)
	mattermost, _ := channels["mattermost"].(map[string]any)
	accounts, _ := mattermost["accounts"].(map[string]any)
	bindings, _ := config["bindings"].([]any)
	var slugs []string
	for _, entry := range entries {
		slug := entry.Name()
		if entry.IsDir() && len(slug) >= 2 && len(slug) <= 24 && mountedSlugRe.MatchString(slug) && defaultAgentWired(agents, accounts, bindings, slug) {
			slugs = append(slugs, slug)
		}
	}
	sort.Strings(slugs)
	return slugs, true
}

func defaultAgentWired(agents, accounts map[string]any, bindings []any, slug string) bool {
	agentID, accountID := "octogee-"+slug+"-coach", slug+"-coach"
	listed := false
	if keyed, ok := agents["entries"].(map[string]any); ok {
		_, listed = keyed[agentID]
	} else {
		list, _ := agents["list"].([]any)
		for _, item := range list {
			if agent, ok := item.(map[string]any); ok && agent["id"] == agentID {
				listed = true
			}
		}
	}
	if _, ok := accounts[accountID]; !listed || accounts == nil || !ok {
		return false
	}
	for _, item := range bindings {
		binding, _ := item.(map[string]any)
		match, _ := binding["match"].(map[string]any)
		if binding["agentId"] == agentID && match["channel"] == "mattermost" && match["accountId"] == accountID {
			return true
		}
	}
	return false
}

func StartChatActivityDemand(ctx context.Context, broker *HTTPRuntimeBroker, getenv func(string) string, log func(level, message string)) func() {
	ctx, cancel := context.WithCancel(ctx)
	reporter := NewChatDemandReporter(broker, log)
	mmURL := strings.TrimSpace(getenv("MM_INTERNAL_URL"))
	if mmURL == "" {
		mmURL = "https://mm-test.invalid"
	}
	listeners := NewChatActivityListeners(ChatActivityListenerConfig{
		Dial:       MattermostChatActivityDialer(mmURL, chatActivityIdleTimeout),
		OnActivity: func(report ChatActivityReport) { go reporter.Report(ctx, report) },
		Log:        log,
	})
	reconciler := &ChatActivityReconciler{
		UsersDir:   envOr(getenv, "CUSTOMERS_DIR", "/home/node/.openclaw/customers"),
		ConfigPath: envOr(getenv, "OPENCLAW_CONFIG", "/home/node/.openclaw/openclaw.json"),
		Resolve:    broker.ResolveChatActivityIdentity,
		Agents:     listeners,
		Log:        log,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		reconciler.Run(ctx, time.Minute)
	}()
	return func() {
		cancel()
		<-done
		listeners.Stop()
	}
}

func envOr(getenv func(string) string, key, fallback string) string {
	if value := strings.TrimSpace(getenv(key)); value != "" {
		return value
	}
	return fallback
}
