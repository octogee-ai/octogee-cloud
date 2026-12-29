package openshellproducer

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// LifecycleConfig is for the trusted TEST owner only, never the worker
// gateway. The two UIDs and the boot are pinned independently of the log.
type LifecycleConfig struct {
	Enabled                              bool
	WorkerID, BootID, JournalDir, Socket string
	MeterUID                             uint32
}

// Confirmation is a durable observation at the original time of the
// transition, not at the time of replay. The authoritative boot log owns
// the ordinal, CLOCK_BOOTTIME instant and single reconciled UTC anchor.
// Neither ownership nor the right to record an allocation comes from it.
type Confirmation struct {
	BootID, WorkerID, Realm, WorkspaceID, PlacementID string
	Epoch                                             uint64
	Sequence, MonotonicMS, UnixMS                     int64
	WorkloadID, SessionID, AttemptID, Kind            string
	// StageID distinguishes private owner reservations even within one
	// millisecond. Omit it on direct and legacy records to preserve log
	// bytes. It is never included in a usage event.
	StageID string `json:"stageId,omitempty"`
	// Keep the intended path separate from the optional identifier. A
	// missing identifier must never convert a reservation to direct use.
	RequiresStage bool `json:"requiresStage,omitempty"`
	// A withdrawal invalidates existing direct witnesses at its ordinal.
	Withdrawal uint64 `json:"withdrawal,omitempty"`
}

// LifecycleOwner runs in the same trusted process. Confirmation reads a
// committed record at the requested offset or waits for it until canceled.
// Placement independently resolves the immutable historical binding at that
// ordinal. A later fence must never rewrite a prior snapshot.
// Neither method may delegate to a gateway, tenant or untrusted input.
type LifecycleOwner interface {
	Confirmation(ctx context.Context, bootID string, sequence int64) (Confirmation, error)
	Placement(ctx context.Context, placementID string, epoch uint64, sequence int64) (pool.Placement, error)
}

// RunLifecycle tails a trusted, append-only TEST boot log. On termination
// restart with the same volume and log. No new observations are inferred
// on EOF, lease expiry, restart, disconnection or a failed confirmation.
func RunLifecycle(ctx context.Context, c LifecycleConfig, owner LifecycleOwner) error {
	uid := uint32(os.Geteuid())
	boot, err := bootID()
	if !c.Enabled || owner == nil || err != nil || boot != c.BootID || uid == c.MeterUID || !ValidPeerUID(uid) || !ValidPeerUID(c.MeterUID) || !ValidObserverSocket(c.Socket) {
		return errInvalid
	}
	if !filepath.IsAbs(c.JournalDir) || filepath.Clean(c.JournalDir) != c.JournalDir || checkParent(c.JournalDir, uid) != nil {
		return errInvalid
	}
	source, err := OpenSource(c.JournalDir, c.WorkerID)
	if err != nil {
		return err
	}
	defer source.Close()
	return source.runLifecycle(ctx, c, owner)
}

func (c LifecycleConfig) validConfirmation(a Confirmation, seq int64) bool {
	return a.BootID == c.BootID && a.WorkerID == c.WorkerID && a.Sequence == seq && activity(a.Kind) && a.Realm != "" && a.WorkspaceID != "" && a.UnixMS > 0
}

func (c LifecycleConfig) observation(ctx context.Context, owner LifecycleOwner, seq int64) (usage.Event, error) {
	var row usage.Event
	a, err := owner.Confirmation(ctx, c.BootID, seq)
	if err != nil {
		return row, err
	}
	if !c.validConfirmation(a, seq) {
		return row, errInvalid
	}
	p, err := owner.Placement(ctx, a.PlacementID, a.Epoch, seq)
	if err != nil {
		return row, err
	}
	return c.boundEvent(a, p, seq)
}

func (c LifecycleConfig) boundEvent(a Confirmation, p pool.Placement, seq int64) (usage.Event, error) {
	var row usage.Event
	if !c.validConfirmation(a, seq) {
		return row, errInvalid
	}
	if p.WorkerID != c.WorkerID || p.Realm != a.Realm || p.WorkspaceID != a.WorkspaceID || p.PlacementID != a.PlacementID || p.Epoch != a.Epoch || p.ConfirmedAt.IsZero() || a.UnixMS < p.ConfirmedAt.UnixMilli() {
		return row, errInvalid
	}
	// A cleanup observation can legitimately arrive after a fence. Never
	// convert a stale start into a current start or manufacture its stop.
	if a.Kind == usage.SessionStart || a.Kind == usage.WorkloadStart {
		if p.Phase != "active" || a.UnixMS >= p.ExpiresAt.UnixMilli() || (!p.FencedAt.IsZero() && a.UnixMS >= p.FencedAt.UnixMilli()) {
			return row, errInvalid
		}
	} else if p.Phase != "active" && p.Phase != "fenced" && p.Phase != "verified" {
		return row, errInvalid
	}
	row = usage.Event{Version: 1, Environment: "test", TenantID: p.TenantID, BuilderID: p.BuilderID, WorkerID: p.WorkerID, PlacementID: p.PlacementID, Epoch: int64(p.Epoch),
		BootID: a.BootID, Sequence: a.Sequence, MonotonicMS: a.MonotonicMS, UnixMS: a.UnixMS, WorkloadID: a.WorkloadID, SessionID: a.SessionID, AttemptID: a.AttemptID, Kind: a.Kind}
	return row, usage.Validate(row)
}

type meterProbeKey struct{}
type probeReply chan error

// ProbeMeter requires a fresh receipt through this owner's authenticated
// stream. Use the live callback context or a bounded child. A directory lock
// alone may outlive the previous owner. Neither proves collector delivery.
func ProbeMeter(ctx context.Context, dir string) bool {
	probes, _ := ctx.Value(meterProbeKey{}).(chan probeReply)
	if probes == nil || ctx.Err() != nil || !IntakeReady(dir) {
		return false
	}
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	reply := make(probeReply, 1)
	select {
	case <-wait.Done():
		return false
	case probes <- reply:
	}
	select {
	case <-wait.Done():
		return false
	case err := <-reply:
		return err == nil && IntakeReady(dir) && wait.Err() == nil
	}
}

func (s *Source) runLifecycle(ctx context.Context, c LifecycleConfig, owner LifecycleOwner) (result error) {
	// No delivery goroutine exists yet. Verify the last receipt and every
	// pending record before publishing the socket, including after a crash
	// between append and the meter's receipt. Never skip a disputed offset.
	j := s.journal
	next := j.tail().Last + 1
	live, _ := owner.(*Owner)
	if live != nil {
		if err := live.checkPrefix(c, next-1); err != nil {
			return err
		}
	}
	for seq := max(int64(1), j.ack.Last); seq < next; seq++ {
		row, err := c.observation(ctx, owner, seq)
		if err != nil {
			return err
		}
		if err = s.Retry(row); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// One publisher per socket directory, even across journal changes.
	dir, err := os.Open(filepath.Dir(c.Socket))
	if err != nil {
		return err
	}
	defer dir.Close()
	if syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errStorage
	}
	ln, err := listenLifecycle(c.Socket)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	probes := make(chan probeReply)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.AcceptUnix()
			if err != nil {
				cancel(err)
				return
			}
			err = s.deliver(ctx, conn, c.MeterUID, probes)
			conn.Close()
			// Only a lost connection or failed peer is disposable. Corrupt
			// source storage must also wake a blocked read on the owner log.
			if errors.Is(err, errStorage) || errors.Is(err, ErrFull) {
				cancel(err)
				return
			}
		}
	}()
	defer func() { cancel(nil); ln.Close(); <-done; os.Remove(c.Socket) }()
	if live != nil && live.watch != nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			err := live.watch(context.WithValue(ctx, meterProbeKey{}, probes), live)
			if err == nil {
				err = errInvalid
			}
			cancel(err)
		}()
		// A tail read can observe a storage fault before the writer
		// unwinds. Preserve it for the watcher. An earlier cancellation
		// from the parent or delivery loop remains authoritative.
		defer func() { cancel(result); <-stopped }()
	}
	for seq := next; ; seq++ {
		row, err := c.observation(ctx, owner, seq)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return err
		}
		for {
			err = s.Retry(row)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrFull) && !errors.Is(err, ErrClockUnstable) {
				return err
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Second):
			}
		}
	}
}

// Only a private directory dedicated to this single locked source may
// contain the socket. Refuse foreign or non-socket entries after a crash.
func listenLifecycle(path string) (*net.UnixListener, error) {
	uid := uint32(os.Geteuid())
	if !ValidObserverSocket(path) {
		return nil, errInvalid
	}
	if err := checkParent(filepath.Dir(path), uid); err != nil {
		return nil, err
	}
	// Stage under a reserved name. Publishing by rename prevents a
	// concurrent meter from treating the socket's initial umask as a
	// permanent authorization failure. The dedicated parent and source
	// journal have a single writer.
	staging := filepath.Join(filepath.Dir(path), ".n")
	if staging == path || !ValidObserverSocket(staging) {
		return nil, errInvalid
	}
	for _, name := range []string{staging, path} {
		st, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || st.Mode()&os.ModeSocket == 0 || st.Sys().(*syscall.Stat_t).Uid != uid {
			return nil, errInvalid
		}
		// A crash between bind and chmod can leave the reserved staging
		// socket unwritable. Linux requires write permission to probe it.
		if name == staging && st.Mode().Perm()&0200 == 0 {
			if err := os.Chmod(staging, 0600); err != nil {
				return nil, err
			}
		}
		// Never unlink a running listener even if another process ignored
		// the directory lock.
		conn, dialErr := net.DialTimeout("unix", name, time.Second)
		if dialErr == nil {
			conn.Close()
			return nil, errInvalid
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, dialErr
		}
		if err = os.Remove(name); err != nil {
			return nil, err
		}
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: staging, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(staging, 0660); err == nil {
		err = os.Rename(staging, path)
	}
	if err != nil {
		ln.Close()
		return nil, err
	}
	ln.SetUnlinkOnClose(false)
	return ln, nil
}
