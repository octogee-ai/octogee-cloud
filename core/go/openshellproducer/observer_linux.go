package openshellproducer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// Transition is supplied only by a trusted lifecycle owner after it has
// verified the placement and witnessed a session or workload state change.
type Transition struct {
	TenantID, BuilderID, PlacementID       string
	Epoch                                  int64
	WorkloadID, SessionID, AttemptID, Kind string
}

// Source owns one sequencing stream. Never copy an open Source.
type Source struct {
	reserved usage.Event // protected by journal.mu, including while Retry verifies the clock
	clock    clockReader
	journal  *Journal
	ready    chan struct{}
}

func bootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	id := strings.TrimSpace(string(b))
	if err != nil || len(id) != 36 || !bootIDPattern.MatchString(id) {
		return "", errInvalid
	}
	return id, nil
}

// ErrRetryRequired leaves the incoming transition unassigned. The owner
// must retry the earlier unresolved event before admitting another one.
var ErrRetryRequired = errors.New("earlier TEST observation needs retry")

// ErrClockUnstable means no reliable UTC offset was observed. Retain the
// returned transition and use Retry before recording further activity.
var ErrClockUnstable = errors.New("unstable TEST observation clock")

// ErrClockOffset holds an observation at its original sequence until the
// established UTC offset can be reconciled. Never skip or restamp it.
var ErrClockOffset = errors.New("TEST observation clock offset disputed")

type clockReading struct{ before, elapsed, after int64 }
type clockReader func() (clockReading, error)

// CLOCK_BOOTTIME includes suspend and survives process restarts.
func linuxClock() (clockReading, error) {
	var stamp syscall.Timespec
	before := time.Now().UnixMilli()
	const clockBoottime = 7
	_, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockBoottime, uintptr(unsafe.Pointer(&stamp)), 0)
	now := time.Now().UnixMilli()
	if errno != 0 {
		return clockReading{}, errInvalid
	}
	return clockReading{before, stamp.Nano() / 1e6, now}, nil
}

// Retry only the offset measurement. Moving the actual observation time
// forward after a scheduling pause would distort usage.
func (read clockReader) sample() (elapsed, anchor int64, err error) {
	for n := range 3 {
		v, err := read()
		if err != nil {
			return 0, 0, err
		}
		if n == 0 {
			elapsed = v.elapsed
		}
		if v.after >= v.before && v.after-v.before <= 50 {
			return elapsed, v.after - v.elapsed, nil
		}
	}
	return elapsed, 0, ErrClockUnstable
}

func matchesClock(anchor, observed int64) bool {
	return anchor >= observed-1000 && anchor <= observed+1000
}

func activity(kind string) bool {
	switch kind {
	case usage.SessionStart, usage.SessionStop, usage.WorkloadStart, usage.WorkloadStop:
		return true
	}
	return false
}

// OpenSource binds an exclusive source journal to the actual Linux boot.
// Use a fresh persistent directory per boot and a different volume from
// the forwarder. Source restart on the same boot recovers pending records.
func OpenSource(dir, workerID string) (*Source, error) {
	boot, err := bootID()
	if err != nil {
		return nil, err
	}
	j, err := Open(dir, workerID, boot)
	if err != nil {
		return nil, err
	}
	return &Source{clock: linuxClock, journal: j, ready: make(chan struct{}, 1)}, nil
}

func (s *Source) Close() error { return s.journal.Close() }

// Record sequences confirmed transitions in the journal's critical section.
// A storage error can be ambiguous. Retain the returned observation and
// reconcile it before recording any further activity. Never restamp a retry.
func (s *Source) Record(t Transition) (usage.Event, error) {
	var row usage.Event
	if !activity(t.Kind) {
		return row, errInvalid
	}
	j := s.journal
	j.mu <- struct{}{}
	defer j.unlock()
	if j.failed {
		return row, errStorage
	}
	if s.reserved.Sequence != 0 {
		return row, ErrRetryRequired
	}
	elapsed, anchor, err := s.clock.sample()
	last := j.tail()
	if err != nil && err != ErrClockUnstable {
		return row, err
	}
	if err == nil && last.Last > 0 && !matchesClock(last.Anchor, anchor) {
		err = ErrClockOffset
	}
	if last.Last > 0 {
		anchor = last.Anchor
	}
	row = usage.Event{Version: 1, Environment: "test", WorkerID: last.Worker, BootID: last.Boot, Sequence: last.Last + 1,
		UnixMS: anchor + elapsed, MonotonicMS: elapsed, TenantID: t.TenantID, BuilderID: t.BuilderID, Epoch: t.Epoch, PlacementID: t.PlacementID,
		WorkloadID: t.WorkloadID, SessionID: t.SessionID, AttemptID: t.AttemptID, Kind: t.Kind}
	if err != nil {
		// Only the first transition lacks an established UTC anchor. Never
		// forward an unstamped row. Retry resolves its offset on recovery.
		if last.Last == 0 {
			row.UnixMS = 0
		}
		if err := s.reserve(row); err != nil {
			return usage.Event{}, err
		}
		return row, err
	}
	err = s.save(row)
	if errors.Is(err, ErrFull) {
		s.reserved = row
	}
	return row, err
}

// Before reserving an uncommitted event, apply the journal's identity,
// sequence and timing checks under its lock. A first observation may not
// have a UTC anchor yet. Only validate a copy with a zero offset in that
// case, and require the original, unstamped event on retry.
func (s *Source) reserve(row usage.Event) error {
	if row.Sequence != s.journal.tail().Last+1 {
		return errInvalid
	}
	check := row
	if check.Sequence == 1 && check.UnixMS == 0 {
		check.UnixMS = check.MonotonicMS
	}
	if _, err := s.journal.describe([]usage.Event{check}, nil); err != nil {
		return err
	}
	s.reserved = row
	return nil
}

func (s *Source) save(row usage.Event) error {
	if err := s.journal.appendLocked([]usage.Event{row}); err != nil {
		return err
	}
	select {
	case s.ready <- struct{}{}:
	default:
	}
	return nil
}

// Retry preserves the time and sequence of an interrupted Record. The
// journal checks every field on replay, including after acknowledgment.
func (s *Source) Retry(row usage.Event) error {
	s.journal.mu <- struct{}{}
	defer s.journal.unlock()
	if !activity(row.Kind) {
		return errInvalid
	}
	// Compare before verifying the clock. Retry can resolve a provisional
	// first UTC stamp, but its caller must supply the exact original event.
	last := s.journal.tail()
	if s.reserved.Sequence != 0 && row.Sequence > last.Last && row != s.reserved {
		return errInvalid
	}
	if err := s.journal.checkObservation(row, nil, true); err != nil {
		return err
	}
	// Recovery can start here with no in-memory reservation. Keep the
	// caller's original representation even if verification filled in UTC.
	original := row
	err := s.clock.verify(&row, &last)
	if err == nil {
		err = s.save(row)
	}
	if err != nil {
		if row.Sequence > last.Last && (err == ErrClockUnstable || err == ErrClockOffset || errors.Is(err, ErrFull)) {
			if holdErr := s.reserve(original); holdErr != nil {
				return holdErr
			}
		}
		return err
	}
	if row.Sequence == s.reserved.Sequence {
		s.reserved = usage.Event{}
	}
	return nil
}

func (read clockReader) verify(e *usage.Event, retry *cursor) error {
	elapsed, anchor, err := read.sample()
	if err != nil && err != ErrClockUnstable {
		return err
	}
	if e.MonotonicMS > elapsed {
		return errInvalid
	}
	if err != nil {
		return err
	}
	if retry != nil && e.Sequence == 1 && e.UnixMS == 0 {
		// A prior Retry may itself have committed before its caller crashed.
		offset := anchor
		if retry.Last > 0 {
			offset = retry.Anchor
		}
		e.UnixMS = e.MonotonicMS + offset
	}
	if !matchesClock(e.UnixMS-e.MonotonicMS, anchor) {
		return ErrClockOffset
	}
	return nil
}

// Verify kernel credentials on the connected socket at both endpoints.
// The overflow UID cannot distinguish unmapped user namespace identities.
func peer(c *net.UnixConn, uid uint32) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	if err = raw.Control(func(fd uintptr) { cred, _ = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) }); err != nil || cred == nil || cred.Uid != uid || !ValidPeerUID(uid) {
		return errInvalid
	}
	return nil
}

// Deliver serves one accepted private Unix stream. The caller owns the
// listener and accepts another connection after disconnect. An empty
// keepalive exercises the channel only, never the journal or the collector.
func (s *Source) Deliver(ctx context.Context, c *net.UnixConn, meterUID uint32) error {
	return s.deliver(ctx, c, meterUID, nil)
}

func (s *Source) deliver(ctx context.Context, c *net.UnixConn, meterUID uint32, probes <-chan probeReply) error {
	if err := peer(c, meterUID); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { c.Close() })()
	send := func(_ context.Context, body []byte) error {
		if err := c.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return err
		}
		if _, err := c.Write(append(body, '\n')); err != nil {
			return err
		}
		var receipt [sha256.Size]byte
		if _, err := io.ReadFull(c, receipt[:]); err != nil {
			return err
		}
		if receipt != sha256.Sum256(body) {
			return errInvalid
		}
		return nil
	}
	j := s.journal
	first := true
	for {
		if err := j.lockContext(ctx); err != nil {
			return err
		}
		last := j.tail()
		idle := j.ack.Last == last.Last
		j.unlock()
		// An empty source still proves the two-way authenticated channel.
		if first && idle {
			if err := send(ctx, nil); err != nil {
				return err
			}
		}
		first = false
		if _, err := j.flush(ctx, destination{last.Worker, send}, last.Last); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case reply := <-probes:
			// Only this loop writes frames and consumes receipts. Probe outside
			// the journal lock, and never wait for a caller that timed out.
			err := send(ctx, nil)
			reply <- err
			if err != nil {
				return err
			}
		case <-time.After(30 * time.Second):
			if err := send(ctx, nil); err != nil {
				return err
			}
		case <-s.ready:
		}
	}
}

// Require a real socket in a private source-owned or root-owned directory.
// A sticky ancestor (e.g. /tmp) may protect an owned child, never the socket.
func checkSocket(path string, uid uint32) error {
	if !ValidObserverSocket(path) {
		return errInvalid
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Uid != uid || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0007 != 0 {
		return errInvalid
	}
	return checkParent(filepath.Dir(path), uid)
}

func checkParent(dir string, uid uint32) error {
	for p := dir; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		owner := info.Sys().(*syscall.Stat_t).Uid
		if !info.IsDir() || owner != 0 && owner != uid || info.Mode().Perm()&0022 != 0 && (p == dir || info.Mode()&os.ModeSticky == 0) {
			return errInvalid
		}
		if p == "/" {
			return nil
		}
	}
}

// Never classify a wrong boot, gap or conflicting replay as transient
// clock noise. The journal lock also protects against concurrent delivery.
func (j *Journal) checkObservation(row usage.Event, body []byte, retry bool) error {
	if j.failed {
		return errStorage
	}
	last := j.tail()
	if retry && row.Sequence == 1 && row.UnixMS == 0 {
		// The initial retry may need the previously committed UTC anchor.
		row.UnixMS = last.Anchor + row.MonotonicMS
	}
	batch := []usage.Event{row}
	if body == nil && row.Sequence <= last.Last {
		// Bound field sizes before encoding a replay from the local caller.
		if usage.Validate(row) != nil {
			return errInvalid
		}
		body, _ = json.Marshal(batch)
	}
	c, err := j.describe(batch, body)
	if err != nil {
		return err
	}
	return j.checkPosition(c)
}

func (j *Journal) appendObservation(ctx context.Context, batch []usage.Event, body []byte, clock clockReader) error {
	if err := j.lockContext(ctx); err != nil {
		return err
	}
	defer j.unlock()
	if err := j.checkObservation(batch[0], body, false); err != nil {
		return err
	}
	if err := clock.verify(&batch[0], nil); err != nil {
		return err
	}
	return j.appendLocked(batch)
}

func (j *Journal) receive(ctx context.Context, path string, uid uint32, wake chan<- struct{}, clock clockReader, readinessDir string) error {
	if err := checkSocket(path, uid); err != nil {
		return err
	}
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := peer(conn.(*net.UnixConn), uid); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	reader := bufio.NewReaderSize(conn, 16<<10)
	for {
		if err := conn.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
			return err
		}
		frame, err := reader.ReadSlice('\n')
		if err != nil {
			return err
		}
		body := frame[:len(frame)-1]
		if len(body) > 0 {
			var batch []usage.Event
			if json.Unmarshal(body, &batch) != nil || len(batch) != 1 || !activity(batch[0].Kind) {
				return errInvalid
			}
			// No unknown fields, duplicate keys or alternate wire encodings.
			canonical, err := json.Marshal(batch)
			if err != nil || !bytes.Equal(body, canonical) {
				return errInvalid
			}
			if err := j.appendObservation(ctx, batch, body, clock); err != nil {
				return err
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		receipt := sha256.Sum256(body)
		if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		if _, err := conn.Write(receipt[:]); err != nil {
			return err
		}
		if readinessDir != "" {
			lock, err := readyLock(ctx, readinessDir)
			if err != nil {
				return err
			}
			defer lock.Close()
			readinessDir = ""
		}
	}
}

// Observe reconnects to one local trusted source. Drain independently so
// pending events survive source outages and unavailable collectors never
// block ingestion until the disk queue itself applies backpressure.
func (j *Journal) Observe(ctx context.Context, s *Sender, path string, uid uint32) error {
	return j.ObserveWithReadiness(ctx, s, path, uid, "")
}

// ObserveWithReadiness holds an exclusive lock on a private, meter-only
// directory during authenticated intake. A crashed process leaves no marker.
func (j *Journal) ObserveWithReadiness(ctx context.Context, s *Sender, path string, uid uint32, readinessDir string) (result error) {
	boot, err := bootID()
	if err != nil || !ValidObserverSocket(path) || !ValidPeerUID(uid) {
		return errInvalid
	}
	if err := j.lockContext(ctx); err != nil {
		return err
	}
	ok := j.ack.Boot == boot && s != nil && s.worker == j.ack.Worker
	j.unlock()
	if !ok {
		return errInvalid
	}
	ctx, cancel := context.WithCancelCause(ctx)
	var drainTimer *time.Timer
	var terminal error
	wake := make(chan struct{}, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			err := j.receive(ctx, path, uid, wake, linuxClock, readinessDir)
			// Clock noise closes the stream without an acknowledgment. The
			// source still owns the same observation for the next connection.
			if errors.Is(err, errStorage) || errors.Is(err, ErrRetryExpired) || errors.Is(err, errInvalid) || errors.Is(err, bufio.ErrBufferFull) || errors.Is(err, os.ErrPermission) {
				terminal = err
				// Bound the entire final drain from the moment intake fails,
				// including a POST already in progress or a long retry delay.
				drainTimer = time.AfterFunc(3*time.Second, func() { cancel(err) })
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	defer func() {
		cancel(nil)
		<-finished
		if terminal != nil {
			drainTimer.Stop()
			if result == nil {
				result = terminal
			} else if result != terminal {
				result = errors.Join(terminal, result)
			}
		}
	}()
	delay := time.Second
	stopping := finished
	retried := false
	for {
		// Flush snapshots its tail. On terminal intake failure take one
		// last snapshot and allow one retry, independent of prior backoff.
		select {
		case <-stopping:
			stopping = nil
			delay = time.Second
		default:
		}
		_, err := j.Flush(ctx, s)
		if errors.Is(err, errStorage) || errors.Is(err, errInvalid) {
			return err
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if stopping == nil {
			if err == nil || retried {
				return nil
			}
			retried = true
		}
		if err != nil {
			select {
			case <-stopping:
				continue
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(delay):
			}
			delay = min(30*time.Second, delay*2)
			continue
		}
		delay = time.Second
		select {
		case <-stopping:
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-wake:
		}
	}
}

// IntakeReady is an exec probe for a dedicated meter mount. Concurrent
// probes take compatible, shared locks so only the live meter can block them.
func IntakeReady(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == syscall.EWOULDBLOCK
}

func readyLock(ctx context.Context, dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, errStorage
	}
	// Avoid a blocking syscall if the mount is misconfigured. A racing
	// readiness probe only holds its shared lock for a single syscall.
	for range 10 {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if err != syscall.EWOULDBLOCK {
			break
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(time.Millisecond * 10):
		}
	}
	f.Close()
	return nil, errStorage
}
