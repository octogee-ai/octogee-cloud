// Package openshellworker reconciles empty OpenShell workspaces via the
// v0.1.12 CLI. It has no execution, workload or credential issuance API.
//
// The caller must serialize mutations per realm and workspace, fence stale
// placements and quiesce in-flight calls before reusing names. OpenShell's
// name-based CLI has no compare-and-delete. Never share a realm with another
// writer. Pin the binary and read-only mTLS configuration for each client.
package openshellworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Config identifies one trusted realm. SentinelName must name a permanent,
// non-default workspace with no members. Pin its provider ID at bootstrap
// outside this service. Do not learn either it or the role from live output.
type Config struct {
	CredentialCheck                                *func(time.Time) error `json:"-"`
	Realm, Binary, Endpoint, Gateway, ClientTLSDir string
	AdminSubject, AdminRole, IdentityProvider      string
	SentinelName, SentinelID                       string
}

// The optional check is local to a startup snapshot. Keep Config comparable.
func (cfg Config) ValidateCredentials(now time.Time) error {
	if cfg.CredentialCheck == nil {
		return nil
	}
	check := *cfg.CredentialCheck
	if check == nil {
		return errCLI
	}
	return check(now)
}

// Target comes from a durable reservation. Subject is the gateway attribution,
// never the principal granted access. Pin WorkspaceID once Ensure succeeds.
type Target struct {
	// Remember the first observed ID even when a later inventory read
	// fails. The controller persists it before allowing a retry.
	ObserveWorkspace                                    func(string) `json:"-"`
	Realm, Workspace, Subject, PlacementID, WorkspaceID string
	Generation                                          uint64
}

type Client struct {
	config Config
	run    func(context.Context, ...string) ([]byte, error)
}

var (
	identifier     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	placementLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)
	workspaceName  = regexp.MustCompile(`^ocw-[a-f0-9]{15}$`)
	sentinelName   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,17}[a-z0-9])?$`)
	gatewayID      = regexp.MustCompile(`^shared-[a-z0-9]{1,56}$`)
	errScope       = errors.New("OpenShell administrative inventory unavailable")
	errIdentity    = errors.New("OpenShell workspace identity or membership diverged")
	errPending     = errors.New("OpenShell operation unconfirmed")
	errCLI         = errors.New("OpenShell command failed")
)

func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || cfg.Endpoint != "https://"+u.Host || strings.ContainsAny(u.Host, "\\%") {
		return nil, errors.New("invalid OpenShell HTTPS endpoint")
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 || !filepath.IsAbs(cfg.Binary) || !filepath.IsAbs(cfg.ClientTLSDir) ||
		!identifier.MatchString(cfg.Gateway) || !identifier.MatchString(cfg.Realm) || !identifier.MatchString(cfg.SentinelID) ||
		!sentinelName.MatchString(cfg.SentinelName) || workspaceName.MatchString(cfg.SentinelName) || cfg.SentinelName == "default" {
		return nil, errors.New("invalid OpenShell worker route or sentinel")
	}
	for _, v := range []string{cfg.AdminRole, cfg.AdminSubject, cfg.IdentityProvider} {
		if strings.TrimSpace(v) == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v, "\x00\n\r") {
			return nil, errScope
		}
	}
	// Capture the callback value at construction, independently of the
	// caller's mutable variable. Config remains comparable.
	if cfg.CredentialCheck != nil {
		check := *cfg.CredentialCheck
		cfg.CredentialCheck = &check
	}
	c := &Client{config: cfg}
	c.run = c.command
	return c, nil
}

// MemberSubject identifies one broker-controlled user identity. The identity
// issuer must reserve this namespace and withhold credentials from gateways.
func MemberSubject(t Target) string {
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s\x00%d", t.Realm, t.Workspace, t.Subject, t.PlacementID, t.Generation))
	return fmt.Sprintf("octo-session-%x", digest[:20])
}

type workspace struct {
	Name   string            `json:"name"`
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Labels map[string]string `json:"labels"`
}
type member struct {
	Subject string `json:"subject"`
	Role    string `json:"role"`
}

// encoding/json merges repeated object fields, including case aliases on
// structs. Inspect decoded keys at every level first so an empty second
// list or a repeated identity field cannot override contradictory evidence.
func decodeEvidence(raw []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if !utf8.Valid(raw) || !unambiguous(d, 0) {
		return errScope
	}
	// Also reject trailing input.
	return json.Unmarshal(raw, dst)
}

func unambiguous(d *json.Decoder, depth int) bool {
	if depth > 64 {
		return false
	}
	tok, err := d.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	if delim != '{' && delim != '[' {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			raw, err := d.Token()
			name, ok := raw.(string)
			if err != nil || !ok {
				return false
			}
			// The CLI emits ASCII field names. Reject non-ASCII aliases rather
			// than interpreting ambiguous Unicode case folding.
			for i := 0; i < len(name); i++ {
				if name[i] < 0x20 || name[i] > 0x7e {
					return false
				}
			}
			name = strings.ToLower(name)
			if seen[name] {
				return false
			}
			seen[name] = true
		}
		if !unambiguous(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

// Only return well-known errors from read operations. The CLI may have a
// shorter deadline than the reconciliation context. Mutations remain
// unconfirmed on command failure and require separate reconciliation.
func (c *Client) read(ctx context.Context, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.run(ctx, append(args, "-o", "json")...)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	switch {
	case err == nil:
		return raw, nil
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return nil, context.DeadlineExceeded
	default:
		return nil, errCLI
	}
}

// Require the exact pagination contract. A single complete page is the
// supported shard size. Do not infer absence across independently read pages.
func list[T any](ctx context.Context, c *Client, key string, args ...string) ([]T, error) {
	raw, err := c.read(ctx, args...)
	if err != nil {
		return nil, err
	}
	var envelope map[string]json.RawMessage
	var rows []T
	if decodeEvidence(raw, &envelope) != nil || len(envelope) != 2 || string(envelope["next_page_token"]) != `""` ||
		json.Unmarshal(envelope[key], &rows) != nil || rows == nil {
		return nil, errScope
	}
	return rows, nil
}

func (c *Client) members(ctx context.Context, name string) ([]member, error) {
	return list[member](ctx, c, "members", "workspace", "member", "list", "--workspace", name)
}

// A scoped user can see an empty list after losing membership. Require both
// the expected authenticated admin role and visibility of a memberless marker
// on the very same inventory page used for every conclusion of absence.
func (c *Client) inventory(ctx context.Context, t Target, creating bool) (*workspace, map[string]bool, error) {
	cfg := c.config
	if t.Realm != cfg.Realm || !workspaceName.MatchString(t.Workspace) || !gatewayID.MatchString(t.Subject) ||
		!placementLabel.MatchString(t.PlacementID) || t.Generation == 0 || t.WorkspaceID != "" && !identifier.MatchString(t.WorkspaceID) || MemberSubject(t) == cfg.AdminSubject {
		return nil, nil, errIdentity
	}
	var who struct {
		Subject  string   `json:"subject"`
		Roles    []string `json:"roles"`
		Provider string   `json:"identity_provider"`
	}
	raw, err := c.read(ctx, "whoami")
	if err != nil {
		return nil, nil, err
	}
	if decodeEvidence(raw, &who) != nil || who.Subject != cfg.AdminSubject ||
		who.Provider != cfg.IdentityProvider || !slices.Contains(who.Roles, cfg.AdminRole) {
		return nil, nil, errScope
	}
	rows, err := list[workspace](ctx, c, "workspaces", "workspace", "list")
	if err != nil {
		return nil, nil, err
	}
	ids, names := make(map[string]bool, len(rows)), make(map[string]bool, len(rows))
	var sentinel bool
	var found *workspace
	for i := range rows {
		w := &rows[i]
		if !identifier.MatchString(w.Name) || !identifier.MatchString(w.ID) || names[w.Name] || ids[w.ID] {
			return nil, nil, errScope
		}
		names[w.Name], ids[w.ID] = true, true
		if w.Name == cfg.SentinelName {
			sentinel = w.ID == cfg.SentinelID && w.Status == "Active"
		}
		if w.Name == t.Workspace {
			found = w
		} else if w.Labels["placement"] == t.PlacementID {
			// A lost create reply leaves no provider ID to pin. Contradictory
			// names defeat both absence and uniqueness, even on inactive rows
			// or rows with extra labels that could never be adopted.
			return nil, nil, errIdentity
		}
	}
	if !sentinel || found == nil && ids[t.WorkspaceID] {
		return nil, nil, errScope
	}
	if found != nil && !sameIdentity(found, t) {
		return nil, nil, errIdentity
	}
	// Preserve the first unambiguous ID even if the subsequent sentinel
	// read fails. No grant or removal is authorized without that proof.
	if found != nil && t.WorkspaceID == "" && t.ObserveWorkspace != nil {
		t.ObserveWorkspace(found.ID)
	}
	if found != nil && found.Status != "Active" {
		return nil, nil, errIdentity
	}
	proof, err := c.members(ctx, cfg.SentinelName)
	if err != nil {
		return nil, nil, err
	}
	if len(proof) != 0 {
		return nil, nil, errScope
	}
	// Default workspace page size on v0.1.12 is 100, including the marker.
	if creating && found == nil && len(rows) >= 100 {
		return nil, nil, errScope
	}
	return found, ids, nil
}

func attributedTo(w *workspace, t Target) bool {
	return w.Labels["owner"] == t.Workspace && w.Labels["gateway"] == t.Subject &&
		w.Labels["placement"] == t.PlacementID && w.Labels["epoch"] == strconv.FormatUint(t.Generation, 10)
}

func matches(w *workspace, t Target) bool { return w.Status == "Active" && sameIdentity(w, t) }
func sameIdentity(w *workspace, t Target) bool {
	return len(w.Labels) == 4 && attributedTo(w, t) && w.Name == t.Workspace &&
		identifier.MatchString(w.ID) && (t.WorkspaceID == "" || w.ID == t.WorkspaceID)
}

func (c *Client) checkWorkspace(ctx context.Context, t Target) error {
	raw, err := c.read(ctx, "workspace", "get", t.Workspace)
	if err != nil {
		return err
	}
	var w workspace
	if decodeEvidence(raw, &w) != nil || !matches(&w, t) {
		return errIdentity
	}
	return nil
}

func (c *Client) empty(ctx context.Context, t Target) error {
	rows, err := list[json.RawMessage](ctx, c, "sandboxes", "--workspace", t.Workspace, "sandbox", "list")
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return errors.New("OpenShell workspace contains retained workloads")
	}
	return nil
}

// Check proves an existing, pinned workspace is still empty and has exactly
// its original grant. Renewals must never recreate a workspace or restore access.
func (c *Client) Check(ctx context.Context, t Target) error {
	if t.WorkspaceID == "" {
		return errIdentity
	}
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	w, _, err := c.inventory(ctx, t, false)
	if err != nil {
		return err
	}
	if w == nil {
		return errIdentity
	}
	current, err := c.membership(ctx, t)
	if err != nil {
		return err
	}
	if !current.placement || current.foreign {
		return errIdentity
	}
	if err = c.empty(ctx, t); err != nil {
		return err
	}
	return c.checkWorkspace(ctx, t)
}

type grants struct {
	placement, foreign bool
}

// Removal is keyed by subject alone. A duplicate or wrong-role row for
// this placement is ambiguous and must never authorize a mutation.
func (c *Client) membership(ctx context.Context, t Target) (grants, error) {
	members, err := c.members(ctx, t.Workspace)
	if err != nil {
		return grants{}, err
	}
	var found grants
	subject := MemberSubject(t)
	for _, m := range members {
		switch {
		case m.Subject == "":
			return grants{}, errIdentity
		case m.Subject != subject:
			found.foreign = true
		case m.Role != "user" || found.placement:
			return grants{}, errIdentity
		default:
			found.placement = true
		}
	}
	return found, nil
}

func (c *Client) setMember(ctx context.Context, t Target, want bool) error {
	before, err := c.membership(ctx, t)
	if err != nil {
		return err
	}
	// A foreign grant blocks everything except revoking this placement.
	if before.foreign && (want || !before.placement) {
		return errIdentity
	}
	if before.placement == want {
		return nil
	}
	if err := c.checkWorkspace(ctx, t); err != nil {
		return err
	}
	verb := "remove"
	if want {
		verb = "add"
	}
	args := []string{"workspace", "member", verb, "--workspace", t.Workspace, "--subject", MemberSubject(t)}
	if want {
		args = append(args, "--role", "user")
	}
	if _, err := c.run(ctx, args...); err != nil {
		return errPending
	}
	after, err := c.membership(ctx, t)
	if err != nil {
		return err
	}
	if before.foreign || after.foreign {
		return errIdentity
	}
	if after.placement != want {
		return errPending
	}
	return nil
}

// Ensure reconciles an empty, uniquely attributed workspace and user grant.
// After an ambiguous create only the same placement and epoch may adopt it.
// Retain a nonempty ID even on error and pin it on every retry.
func (c *Client) Ensure(ctx context.Context, t Target) (id string, err error) {
	if t.WorkspaceID == "" {
		observe := t.ObserveWorkspace
		var observedID string
		t.ObserveWorkspace = func(uid string) {
			if observedID == "" {
				observedID = uid
				if observe != nil {
					observe(uid)
				}
			}
		}
		defer func() {
			if err != nil {
				id = observedID
			}
		}()
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	w, observed, err := c.inventory(ctx, t, true)
	if err != nil {
		return "", err
	}
	if w == nil {
		if t.WorkspaceID != "" {
			return "", errIdentity
		}
		raw, err := c.run(ctx, "workspace", "create", "--name", t.Workspace, "--label", "owner="+t.Workspace,
			"--label", "gateway="+t.Subject, "--label", "placement="+t.PlacementID, "--label", "epoch="+strconv.FormatUint(t.Generation, 10), "-o", "json")
		w = new(workspace)
		// A subsequent get could repeat a conflicting provider ID. Check it
		// against the complete inventory before authorizing any grant.
		if (err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) || decodeEvidence(raw, w) != nil || !sameIdentity(w, t) || observed[w.ID] {
			return "", errPending
		}
		if t.ObserveWorkspace != nil {
			t.ObserveWorkspace(w.ID)
		}
		if err != nil {
			return "", err
		}
		if w.Status != "Active" {
			return "", errPending
		}
		t.WorkspaceID = w.ID
		pinned, _, err := c.inventory(ctx, t, false)
		if err != nil {
			return "", err
		}
		if pinned == nil {
			return "", errPending
		}
	}
	t.WorkspaceID = w.ID
	if err := c.empty(ctx, t); err != nil {
		return "", err
	}
	if err := c.setMember(ctx, t, true); err != nil {
		return "", err
	}
	if err := c.checkWorkspace(ctx, t); err != nil {
		return "", err
	}
	return w.ID, nil
}

// Remove revokes before checking retained workloads. Success proves only
// provider workspace absence in this realm. The caller still owns independent
// fencing, quiescence, storage and historical placement verification.
func (c *Client) Remove(ctx context.Context, t Target) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	w, _, err := c.inventory(ctx, t, false)
	if err != nil || w == nil {
		return err
	}
	// A lost revoke response must leave the caller able to recognize
	// this exact workspace on retry, even if its name is reused.
	if t.WorkspaceID == "" && t.ObserveWorkspace == nil {
		return errIdentity
	}
	t.WorkspaceID = w.ID
	if err := c.setMember(ctx, t, false); err != nil {
		return err
	}
	if err := c.empty(ctx, t); err != nil {
		return err
	}
	if err := c.checkWorkspace(ctx, t); err != nil {
		return err
	}
	if _, err := c.run(ctx, "workspace", "delete", t.Workspace); err != nil {
		return errPending
	}
	w, _, err = c.inventory(ctx, t, false)
	if err != nil {
		return err
	}
	if w != nil {
		return errPending
	}
	return nil
}
