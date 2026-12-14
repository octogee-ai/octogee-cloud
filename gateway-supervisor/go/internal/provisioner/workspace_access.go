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
	read    func(context.Context) (WorkspaceAccessSnapshot, error)
	dial    openClawIdentityDial
	log     func(string)
	applied string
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
	added, removed, err := r.apply(ctx, snapshot)
	if err != nil {
		return err
	}
	r.applied = snapshot.Revision
	r.log(fmt.Sprintf("[workspace-access] applied %s: %d granted, %d revoked", snapshot.Revision, added, removed))
	return nil
}

func (r *workspaceAccessReconciler) profileID(ctx context.Context, conn openClawIdentityConn) (string, error) {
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
	return self.Profile.ID, nil
}

func (r *workspaceAccessReconciler) signIn(ctx context.Context, user string) (string, error) {
	conn, err := r.dial(ctx, user)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return r.profileID(ctx, conn)
}

func syncChannelMember(ctx context.Context, conn openClawIdentityConn, route channelSessionRoute, profile string, member bool) error {
	params := map[string]any{"agentId": route.agentID, "channel": "mattermost", "peerKind": route.peerKind, "peerId": route.peerID, "profileId": profile, "member": member}
	if route.threadRoot != "" {
		params["threadRootPostId"] = route.threadRoot
	}
	_, err := conn.Request(ctx, "sessions.channel.sync", params)
	return err
}

func (r *workspaceAccessReconciler) apply(ctx context.Context, snapshot WorkspaceAccessSnapshot) (int, int, error) {
	service, err := r.dial(ctx, OpenClawProvisionerServiceIdentity)
	if err != nil {
		return 0, 0, err
	}
	defer service.Close()
	provisionerProfile, err := r.profileID(ctx, service)
	if err != nil {
		return 0, 0, err
	}
	edgeProfile, err := r.signIn(ctx, OpenClawEdgeServiceIdentity)
	if err != nil {
		return 0, 0, err
	}
	ownerProfile, err := r.signIn(ctx, snapshot.OwnerUID)
	if err != nil {
		return 0, 0, err
	}
	desired := map[string]map[string]bool{}
	for _, member := range snapshot.Members {
		if member.UID == snapshot.OwnerUID {
			continue
		}
		profile, err := r.signIn(ctx, member.UID)
		if err != nil {
			return 0, 0, err
		}
		for _, key := range member.Sessions {
			if route, ok := parseChannelSessionKey(key); !ok || route.threadRoot != "" {
				return 0, 0, fmt.Errorf("invalid workspace access session %q", key)
			}
			if desired[key] == nil {
				desired[key] = map[string]bool{}
			}
			desired[key][profile] = true
		}
	}
	raw, err := service.Request(ctx, "sessions.list", map[string]any{"archived": "all", "limit": 10000, "includeUnknown": true})
	if err != nil {
		return 0, 0, err
	}
	var listed struct {
		Sessions []struct {
			Key string `json:"key"`
		} `json:"sessions"`
		HasMore bool `json:"hasMore"`
	}
	if err := decodeRPCResult(raw, &listed); err != nil {
		return 0, 0, err
	}
	if listed.HasMore {
		return 0, 0, errors.New("OpenClaw session directory is incomplete")
	}
	platformAdders := map[string]bool{provisionerProfile: true, edgeProfile: true}
	present := map[string]map[string]bool{}
	var errs []error
	added, removed := 0, 0
	for _, session := range listed.Sessions {
		route, ok := parseChannelSessionKey(session.Key)
		if !ok {
			continue
		}
		raw, err := service.Request(ctx, "session.members.listEvidence", map[string]any{"sessionKey": session.Key, "agentId": route.agentID})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", session.Key, err))
			continue
		}
		var evidence struct {
			Members []struct {
				IdentityID string `json:"identityId"`
				AddedBy    string `json:"addedBy"`
			} `json:"members"`
		}
		if err := decodeRPCResult(raw, &evidence); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", session.Key, err))
			continue
		}
		for _, m := range evidence.Members {
			if route.threadRoot == "" {
				if present[session.Key] == nil {
					present[session.Key] = map[string]bool{}
				}
				present[session.Key][m.IdentityID] = true
			}
			if !platformAdders[m.AddedBy] || m.IdentityID == ownerProfile || desired[route.channelKey][m.IdentityID] {
				continue
			}
			if err := syncChannelMember(ctx, service, route, m.IdentityID, false); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", session.Key, err))
				continue
			}
			removed++
		}
	}
	keys := make([]string, 0, len(desired))
	for key := range desired {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		route, _ := parseChannelSessionKey(key)
		profiles := make([]string, 0, len(desired[key]))
		for profile := range desired[key] {
			profiles = append(profiles, profile)
		}
		slices.Sort(profiles)
		for _, profile := range profiles {
			if present[key][profile] {
				continue
			}
			if err := syncChannelMember(ctx, service, route, profile, true); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				continue
			}
			added++
		}
	}
	return added, removed, errors.Join(errs...)
}
