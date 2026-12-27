package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

const OpenClawEdgeServiceIdentity = "svc:gateway-edge"

type WorkspaceAccessMember struct {
	UID      string   `json:"uid"`
	Sessions []string `json:"sessions"`
}

type WorkspaceAccessSnapshot struct {
	WorkspaceSlug string                  `json:"workspaceSlug"`
	OwnerUID      string                  `json:"ownerUid"`
	Revision      string                  `json:"revision"`
	Members       []WorkspaceAccessMember `json:"members"`
}

func (b *ProvisionerBroker) WorkspaceAccess(ctx context.Context) (WorkspaceAccessSnapshot, error) {
	raw, _, _, err := b.doJSON(ctx, "/internal/fleet/workspace-access", map[string]any{"gatewayId": b.GatewayID}, false)
	if err != nil {
		return WorkspaceAccessSnapshot{}, err
	}
	var snapshot WorkspaceAccessSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return WorkspaceAccessSnapshot{}, err
	}
	return snapshot, nil
}

type openClawIdentityConn interface {
	Request(ctx context.Context, method string, params any) (any, error)
	Close()
}

type openClawIdentityDial func(ctx context.Context, user string) (openClawIdentityConn, error)

type proxyIdentityConn struct {
	conn    *wsClientConn
	timeout time.Duration
}

func (c *proxyIdentityConn) Request(ctx context.Context, method string, params any) (any, error) {
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.conn.request(callCtx, method, params, false)
}

func (c *proxyIdentityConn) Close() { c.conn.close() }

func perUserOpenClawIdentityDial(lookup func(string) string, logFn func(string)) openClawIdentityDial {
	return func(ctx context.Context, user string) (openClawIdentityConn, error) {
		client, ok := newGatewayRPCClient(GatewayRPCOptions{LookupEnv: lookup, Log: logFn, AllowLegacyGatewayTokenFallback: true}, inPodProxyClientAddress).(*wsGatewayRPCClient)
		if !ok {
			return nil, errors.New("OpenClaw RPC client does not support proxy identities")
		}
		if client.proxyErr != nil {
			return nil, client.proxyErr
		}
		if client.proxyIdentity == nil {
			return nil, errors.New("OpenClaw per-user proxy identity is not configured")
		}
		client.proxyIdentity[OpenClawProxyUserHeader] = user
		conn, err := client.openAndConnect(ctx)
		if err != nil {
			return nil, err
		}
		return &proxyIdentityConn{conn: conn, timeout: client.callTimeout}, nil
	}
}

var mattermostIDPattern = regexp.MustCompile(`^[a-z0-9]{26}$`)

type channelSessionRoute struct {
	agentID, peerKind, peerID, threadRoot, channelKey string
}

func parseChannelSessionKey(key string) (channelSessionRoute, bool) {
	parts := strings.Split(key, ":")
	if len(parts) != 5 && len(parts) != 7 || parts[0] != "agent" || parts[1] == "" || parts[2] != "mattermost" ||
		parts[3] != "group" && parts[3] != "channel" || !mattermostIDPattern.MatchString(parts[4]) {
		return channelSessionRoute{}, false
	}
	route := channelSessionRoute{agentID: parts[1], peerKind: parts[3], peerID: parts[4], channelKey: strings.Join(parts[:5], ":")}
	if len(parts) == 7 {
		if parts[5] != "thread" || !mattermostIDPattern.MatchString(parts[6]) {
			return channelSessionRoute{}, false
		}
		route.threadRoot = parts[6]
	}
	return route, true
}

func decodeRPCResult(raw any, out any) error {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, out)
}

type workspaceAccessReconciler struct {
	read           func(context.Context) (WorkspaceAccessSnapshot, error)
	dial           openClawIdentityDial
	log            func(string)
	applied        string
	appliedDesired map[string]map[string]bool
	profiles       map[string]string
}

func (r *workspaceAccessReconciler) run(ctx context.Context, gate *surgeopenclaw.ReadinessGate, wake <-chan struct{}) {
	for ctx.Err() == nil {
		if released, _ := gate.Released(); released {
			break
		}
		if err := sleepCtx(ctx, 250*time.Millisecond); err != nil {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		if err := r.reconcile(ctx); err != nil && ctx.Err() == nil {
			r.log(fmt.Sprintf("[workspace-access] reconcile failed: %v", err))
		}
	}
}

func (r *workspaceAccessReconciler) reconcile(ctx context.Context) error {
	snapshot, err := r.read(ctx)
	if err != nil {
		return err
	}
	if snapshot.Revision == "" || snapshot.OwnerUID == "" {
		return errors.New("workspace access snapshot is incomplete")
	}
	if snapshot.Revision == r.applied {
		return nil
	}
	desired := map[string]map[string]bool{}
	for _, member := range snapshot.Members {
		if member.UID == snapshot.OwnerUID {
			continue
		}
		for _, key := range member.Sessions {
			if route, ok := parseChannelSessionKey(key); !ok || route.threadRoot != "" {
				return fmt.Errorf("invalid workspace access session %q", key)
			}
			if desired[key] == nil {
				desired[key] = map[string]bool{}
			}
			desired[key][member.UID] = true
		}
	}
	scope, removals := desired, true
	if r.applied != "" {
		scope, removals = changedWorkspaceAccess(r.appliedDesired, desired)
	}
	added, removed, err := r.apply(ctx, snapshot.OwnerUID, desired, scope, removals, r.applied == "")
	if err != nil {
		r.applied, r.appliedDesired, r.profiles = "", nil, nil
		return err
	}
	r.applied, r.appliedDesired = snapshot.Revision, desired
	r.log(fmt.Sprintf("[workspace-access] applied %s: %d granted, %d revoked", snapshot.Revision, added, removed))
	return nil
}

func changedWorkspaceAccess(before, after map[string]map[string]bool) (map[string]map[string]bool, bool) {
	changed := map[string]map[string]bool{}
	removals := false
	for key, uids := range after {
		for uid := range uids {
			if !before[key][uid] {
				changed[key] = uids
			}
		}
	}
	for key, uids := range before {
		for uid := range uids {
			if !after[key][uid] {
				changed[key] = after[key]
				removals = true
			}
		}
	}
	return changed, removals
}

type workspaceAccessSession struct {
	conns    map[string]openClawIdentityConn
	profiles map[string]string
	dial     openClawIdentityDial
}

func (s *workspaceAccessSession) conn(ctx context.Context, user string) (openClawIdentityConn, error) {
	if conn, ok := s.conns[user]; ok {
		return conn, nil
	}
	conn, err := s.dial(ctx, user)
	if err != nil {
		return nil, err
	}
	s.conns[user] = conn
	return conn, nil
}

func (s *workspaceAccessSession) profile(ctx context.Context, user string, keep bool) (string, error) {
	if id, ok := s.profiles[user]; ok {
		return id, nil
	}
	conn, err := s.conn(ctx, user)
	if err != nil {
		return "", err
	}
	if !keep {
		delete(s.conns, user)
		defer conn.Close()
	}
	raw, err := conn.Request(ctx, "users.self", map[string]any{})
	if err != nil {
		return "", err
	}
	var self struct {
		Profile struct {
			ID string `json:"id"`
		} `json:"profile"`
	}
	if err := decodeRPCResult(raw, &self); err != nil {
		return "", err
	}
	if self.Profile.ID == "" {
		return "", errors.New("users.self returned no profile")
	}
	s.profiles[user] = self.Profile.ID
	return self.Profile.ID, nil
}

func (s *workspaceAccessSession) close() {
	for _, conn := range s.conns {
		conn.Close()
	}
}

const workspaceAccessSessionPage = 500

func listChannelSessions(ctx context.Context, conn openClawIdentityConn, agents []string) ([]string, error) {
	if len(agents) == 0 {
		agents = []string{""}
	}
	var keys []string
	for _, agent := range agents {
		offset := 0
		for {
			params := map[string]any{"archived": "all", "includeUnknown": true, "limit": workspaceAccessSessionPage, "offset": offset}
			if agent != "" {
				params["agentId"] = agent
			}
			raw, err := conn.Request(ctx, "sessions.list", params)
			if err != nil {
				return nil, err
			}
			var page GatewaySessionsListResult
			if err := decodeRPCResult(raw, &page); err != nil {
				return nil, err
			}
			for _, row := range page.Sessions {
				if _, ok := parseChannelSessionKey(row.Key); ok {
					keys = append(keys, row.Key)
				}
			}
			if !page.HasMore {
				break
			}
			next := offset + len(page.Sessions)
			if page.NextOffset != nil {
				next = *page.NextOffset
			}
			if next <= offset {
				return nil, errors.New("OpenClaw session directory did not advance")
			}
			offset = next
		}
	}
	return keys, nil
}

func syncChannelMember(ctx context.Context, conn openClawIdentityConn, route channelSessionRoute, profile string, member bool) (bool, error) {
	params := map[string]any{"agentId": route.agentID, "channel": "mattermost", "peerKind": route.peerKind, "peerId": route.peerID, "profileId": profile, "member": member}
	if route.threadRoot != "" {
		params["threadRootPostId"] = route.threadRoot
	}
	raw, err := conn.Request(ctx, "sessions.channel.sync", params)
	if err != nil {
		return false, err
	}
	var result struct {
		Changed bool `json:"changed"`
	}
	if err := decodeRPCResult(raw, &result); err != nil {
		return false, err
	}
	return result.Changed, nil
}

func channelPeer(route channelSessionRoute) string { return route.agentID + ":" + route.peerID }

func (r *workspaceAccessReconciler) apply(ctx context.Context, ownerUID string, desired, scope map[string]map[string]bool, removals, full bool) (int, int, error) {
	if len(scope) == 0 && !full {
		return 0, 0, nil
	}
	if r.profiles == nil {
		r.profiles = map[string]string{}
	}
	session := &workspaceAccessSession{conns: map[string]openClawIdentityConn{}, profiles: r.profiles, dial: r.dial}
	defer session.close()
	service, err := session.conn(ctx, OpenClawProvisionerServiceIdentity)
	if err != nil {
		return 0, 0, err
	}
	grantors := map[string]string{}
	for _, identity := range []string{OpenClawProvisionerServiceIdentity, OpenClawEdgeServiceIdentity} {
		profile, err := session.profile(ctx, identity, identity == OpenClawProvisionerServiceIdentity)
		if err != nil {
			return 0, 0, err
		}
		grantors[profile] = identity
	}
	ownerProfile, err := session.profile(ctx, ownerUID, false)
	if err != nil {
		return 0, 0, err
	}
	keys := make([]string, 0, len(scope))
	for key := range scope {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	wanted := map[string]map[string]bool{}
	byPeer := map[string]map[string]bool{}
	agents := map[string]bool{}
	for _, key := range keys {
		route, _ := parseChannelSessionKey(key)
		peer := channelPeer(route)
		agents[route.agentID] = true
		wanted[key] = map[string]bool{}
		if byPeer[peer] == nil {
			byPeer[peer] = map[string]bool{}
		}
		for uid := range desired[key] {
			profile, err := session.profile(ctx, uid, false)
			if err != nil {
				return 0, 0, err
			}
			wanted[key][profile] = true
			byPeer[peer][profile] = true
		}
	}
	var errs []error
	added, removed := 0, 0
	present := map[string]map[string]bool{}
	if removals {
		var agentFilter []string
		if !full {
			for agent := range agents {
				agentFilter = append(agentFilter, agent)
			}
			slices.Sort(agentFilter)
		}
		sessions, err := listChannelSessions(ctx, service, agentFilter)
		if err != nil {
			return 0, 0, err
		}
		for _, key := range sessions {
			route, _ := parseChannelSessionKey(key)
			peer := channelPeer(route)
			if _, inScope := byPeer[peer]; !full && !inScope {
				continue
			}
			raw, err := service.Request(ctx, "session.members.listEvidence", map[string]any{"sessionKey": key, "agentId": route.agentID})
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				continue
			}
			var evidence struct {
				Members []struct {
					IdentityID string `json:"identityId"`
					AddedBy    string `json:"addedBy"`
				} `json:"members"`
			}
			if err := decodeRPCResult(raw, &evidence); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				continue
			}
			if route.threadRoot == "" {
				present[key] = map[string]bool{}
			}
			for _, m := range evidence.Members {
				if route.threadRoot == "" {
					present[key][m.IdentityID] = true
				}
				grantor, platformGrant := grantors[m.AddedBy]
				_, serviceMember := grantors[m.IdentityID]
				if !platformGrant || serviceMember || m.IdentityID == ownerProfile || byPeer[peer][m.IdentityID] {
					continue
				}
				conn, err := session.conn(ctx, grantor)
				if err == nil {
					var changed bool
					changed, err = syncChannelMember(ctx, conn, route, m.IdentityID, false)
					if err == nil && !changed {
						err = errors.New("platform grant was not removed")
					}
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", key, err))
					continue
				}
				removed++
			}
		}
	}
	for _, key := range keys {
		route, _ := parseChannelSessionKey(key)
		profiles := make([]string, 0, len(wanted[key]))
		for profile := range wanted[key] {
			profiles = append(profiles, profile)
		}
		slices.Sort(profiles)
		for _, profile := range profiles {
			if present[key][profile] {
				continue
			}
			changed, err := syncChannelMember(ctx, service, route, profile, true)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				continue
			}
			if changed {
				added++
			}
		}
	}
	return added, removed, errors.Join(errs...)
}
