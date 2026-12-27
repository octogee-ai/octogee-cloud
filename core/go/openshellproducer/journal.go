//go:build darwin || linux

// Package openshellproducer durably forwards confirmed TEST observations.
// A trusted observer supplies all identity, sequence and timing evidence.
// The journal never infers usage or manufactures transitions.
package openshellproducer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"syscall"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const (
	maxBody     = 512 << 10
	maxBatches  = 128
	checkpoint  = "ack"
	reserve     = ".openshell-meter.reserve"
	reserveSize = 64 << 10
	staging     = ".openshell-meter.new"
)

var (
	workerIDPattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)
	// Match the usage journal's visible ASCII IDs. In particular, never
	// let JSON replace invalid UTF-8 in an irreversible boot binding.
	bootIDPattern = regexp.MustCompile(`^[!-~]{1,256}$`)
	errInvalid    = errors.New("invalid TEST meter batch or journal identity")
	errStorage    = errors.New("TEST meter journal unavailable or inconsistent")
	ErrFull       = errors.New("TEST meter journal full")
	// ErrRetryExpired requires reconciliation against the trusted source.
	ErrRetryExpired = errors.New("TEST meter retry predates retained acknowledgments")
)

type cursor struct {
	Worker, Boot                 string
	First, Last, Anchor, Elapsed int64
	Digest                       [sha256.Size]byte
}

func (c cursor) file() string { return fmt.Sprintf("batch-%019d", c.First) }

// Preserve the original cursor fields at the top level. Old checkpoints
// have no History, so only their latest acknowledgment can be proven.
type acknowledgment struct {
	cursor
	Tail    *cursor       `json:"tail,omitempty"`
	History []batchDigest `json:"history,omitempty"`
}

type batchDigest struct {
	First  int64
	Digest [sha256.Size]byte
}

func (a acknowledgment) advance(c cursor) acknowledgment {
	history := a.History
	if len(history) == maxBatches-1 {
		// Preparing an uncommitted checkpoint must not alter live history.
		history = history[1:]
	}
	if a.Last > 0 {
		history = append(history, batchDigest{a.First, a.Digest})
	}
	return acknowledgment{cursor: c, History: history, Tail: a.Tail}
}

type Journal struct {
	mu         chan struct{}
	delivery   chan struct{}
	advanced   chan struct{}
	root       *os.Root
	lock       *os.File
	ack        acknowledgment
	pending    []cursor
	failed     bool
	legacyTail bool
	fresh      bool
	staged     bool
	persist    func(string, []byte) error
}

// Open takes an exclusive non-blocking directory lock. Use a private,
// persistent Unix filesystem with atomic rename, fsync and flock support.
func Open(dir, workerID, bootID string) (*Journal, error) {
	if !workerIDPattern.MatchString(workerID) || !bootIDPattern.MatchString(bootID) {
		return nil, errInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errStorage
	}
	lock, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, errStorage
	}
	j := &Journal{mu: make(chan struct{}, 1), root: root, lock: lock, delivery: make(chan struct{}, 1), advanced: make(chan struct{}), ack: acknowledgment{cursor: cursor{Worker: workerID, Boot: bootID}}}
	j.persist = j.writeAtomic
	st, err := lock.Stat()
	if err != nil || st.Mode().Perm() != 0700 || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil || j.recover(lock.Sync) != nil {
		j.Close()
		return nil, errStorage
	}
	return j, nil
}

// Waiting for another caller's disk sync must respect the caller's
// budget. Once a POST succeeds, finish checkpointing even on cancellation.
func (j *Journal) lockContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case j.mu <- struct{}{}:
		return nil
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case j.mu <- struct{}{}:
		if err := ctx.Err(); err != nil {
			j.unlock()
			return err
		}
		return nil
	}
}
func (j *Journal) unlock() { <-j.mu }

func (j *Journal) Close() error {
	j.mu <- struct{}{}
	defer j.unlock()
	j.failLocked()
	return errors.Join(j.root.Close(), j.lock.Close())
}

func (j *Journal) failLocked() {
	j.failed = true
	if j.advanced != nil {
		close(j.advanced)
		j.advanced = nil
	}
}

// Until the first rename there is no checkpoint to identify this journal.
// Scope the temporary name to the expected worker and boot even if a crash
// precedes the first byte written. Neither identifier can contain a NUL.
func (j *Journal) initialStage() string {
	return fmt.Sprintf(".openshell-meter.init-%x", sha256.Sum256([]byte(j.ack.Worker+"\x00"+j.ack.Boot)))
}

func (j *Journal) scratch() string {
	if j.fresh {
		return j.initialStage()
	}
	return staging
}

// Durability order is file sync, rename and directory sync. A crash can
// leave a staging file but only a committed filename represents acceptance.
func (j *Journal) save(name string, body []byte) error {
	err := j.persist(name, body)
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		// Only the private scratch files may be reclaimed. The previous
		// checkpoint and every accepted batch remain intact until sync.
		if e := j.root.Remove(j.scratch()); e != nil && !errors.Is(e, os.ErrNotExist) {
			return errStorage
		}
		if name != checkpoint {
			// A post-rename error is ambiguous. Only an unpublished
			// append may free an older head and retry on this handle.
			if _, e := j.root.Lstat(name); errors.Is(e, os.ErrNotExist) && j.lock.Sync() == nil {
				return ErrFull
			}
			return errStorage
		}
		if j.root.Remove(reserve) == nil && j.lock.Sync() == nil {
			err = j.persist(name, body)
		}
	}
	if err != nil {
		return errStorage
	}
	return nil
}

// One synced block of incompressible data leaves room for the bounded
// 128-entry checkpoint and directory updates. Old journals can open
// without it, but delivery needs room to record the acknowledgment.
func (j *Journal) ensureReserve() error {
	// Low-space delivery pins the staging file and tail through the POST.
	// Once that sender has exited, its uncommitted file can be discarded.
	if j.staged {
		if len(j.delivery) != 0 {
			return ErrFull
		}
		if err := j.dropStaged(); err != nil {
			return err
		}
	}
	st, err := j.root.Lstat(reserve)
	if errors.Is(err, os.ErrNotExist) {
		b := make([]byte, reserveSize)
		rand.Read(b)
		err = j.save(reserve, b)
		if errors.Is(err, ErrFull) {
			return fmt.Errorf("%w: free space for checkpoint reserve", err)
		}
		return err
	}
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() != reserveSize+sha256.Size {
		return errStorage
	}
	return nil
}

func (j *Journal) writeAtomic(name string, body []byte) error {
	return writePrivate(j.root, j.lock, j.scratch(), name, body)
}

func writePrivate(root *os.Root, lock *os.File, tmp, name string, body []byte) error {
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(body)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(digest[:])
	}
	if err == nil {
		_, err = f.Write(body)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if name == staging {
		// This is a provisional checkpoint. Publish only after a 204.
		return nil
	}
	if err = root.Rename(tmp, name); err != nil {
		return err
	}
	return lock.Sync()
}

func (j *Journal) load(name string) ([]byte, error) { return loadPrivate(j.root, name) }

func loadPrivate(root *os.Root, name string) ([]byte, error) {
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > maxBody+sha256.Size {
		return nil, errStorage
	}
	b, err := root.ReadFile(name)
	if err != nil || len(b) <= sha256.Size || sha256.Sum256(b[sha256.Size:]) != [sha256.Size]byte(b[:sha256.Size]) {
		return nil, errStorage
	}
	return b[sha256.Size:], nil
}

func (j *Journal) recover(syncCheckpoint func() error) error {
	names, err := j.lock.Readdirnames(maxBatches + 4)
	if err != nil && err != io.EOF || len(names) > maxBatches+3 {
		return errStorage
	}
	if len(names) == 1 && names[0] == j.initialStage() {
		// No committed entries can precede this write. A torn initial
		// checkpoint is disposable only in this exact directory state.
		st, err := j.root.Lstat(names[0])
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() & ^os.FileMode(0600) != 0 || st.Size() > maxBody+sha256.Size ||
			j.root.Remove(names[0]) != nil || syncCheckpoint() != nil {
			return errStorage
		}
		names = nil
	}
	if len(names) == 0 {
		// A drain or rejected input must not commit configuration.
		j.fresh = true
		return nil
	}
	if !slices.Contains(names, checkpoint) {
		return errStorage
	}
	raw, err := j.load(checkpoint)
	var ack acknowledgment
	if err != nil || json.Unmarshal(raw, &ack) != nil || ack.Worker != j.ack.Worker || ack.Boot != j.ack.Boot {
		return errStorage
	}
	if len(ack.History) >= maxBatches {
		return errStorage
	}
	first := ack.First
	for i := len(ack.History) - 1; i >= 0; i-- {
		prior := ack.History[i].First
		if prior <= 0 || prior >= first || first-prior > 256 {
			return errStorage
		}
		first = prior
	}
	j.ack = ack
	var duplicate string
	slices.Sort(names)
	for _, name := range names {
		if name == reserve {
			if j.ensureReserve() != nil {
				return errStorage
			}
			continue
		}
		if name == checkpoint || name == staging {
			continue
		}
		body, err := j.load(name)
		var events []usage.Event
		if err != nil || json.Unmarshal(body, &events) != nil || len(events) == 0 {
			return errStorage
		}
		// The prior writer may have died just after renaming the
		// checkpoint. Make that rename durable before dropping its batch.
		if name == ack.file() && sha256.Sum256(body) == ack.Digest {
			duplicate = name
			continue
		}
		info, err := j.describe(events, body)
		if err != nil || name != info.file() || info.First != j.tail().Last+1 || len(j.pending) >= maxBatches {
			return errStorage
		}
		j.pending = append(j.pending, info)
	}
	// A missing final batch is otherwise indistinguishable from a shorter
	// queue. A crash may leave a complete batch just ahead of the checkpoint.
	if ack.Tail != nil && *ack.Tail != ack.cursor && !slices.Contains(j.pending, *ack.Tail) {
		return errStorage
	}
	// Never reclaim anything on the strength of a filename alone.
	// Validate all committed entries before changing the directory.
	if slices.Contains(names, staging) {
		st, err := j.root.Lstat(staging)
		if err != nil || !st.Mode().IsRegular() || st.Size() > maxBody+sha256.Size {
			return errStorage
		}
	}
	if duplicate != "" && (syncCheckpoint() != nil || j.root.Remove(duplicate) != nil) {
		return errStorage
	}
	if slices.Contains(names, staging) && j.root.Remove(staging) != nil {
		return errStorage
	}
	tail := j.tail()
	if len(j.pending) > 0 && (ack.Tail == nil || *ack.Tail != tail) {
		j.ack.Tail = &tail
		if ack.Tail == nil {
			// Legacy journals had no tail commitment or reserve. Keep
			// replay available on full disks and migrate on the next
			// append or acknowledgment that writes a checkpoint.
			j.legacyTail = true
			return j.lock.Sync()
		}
		encoded, _ := json.Marshal(j.ack)
		return j.save(checkpoint, encoded)
	}
	return j.lock.Sync()
}

func (j *Journal) tail() cursor {
	if len(j.pending) == 0 {
		return j.ack.cursor
	}
	return j.pending[len(j.pending)-1]
}

func (j *Journal) describe(events []usage.Event, body []byte) (cursor, error) {
	if len(events) == 0 || len(events) > 256 || len(body) > maxBody {
		return cursor{}, errInvalid
	}
	prev := j.tail()
	first := events[0]
	c := cursor{Worker: prev.Worker, Boot: prev.Boot, First: first.Sequence, Last: first.Sequence - 1, Anchor: first.UnixMS - first.MonotonicMS, Digest: sha256.Sum256(body)}
	for _, e := range events {
		if usage.Validate(e) != nil || e.Environment != "test" || e.WorkerID != c.Worker || e.BootID != c.Boot ||
			e.Sequence != c.Last+1 || e.Sequence == math.MaxInt64 || e.MonotonicMS < c.Elapsed ||
			c.Anchor < 0 || e.UnixMS-e.MonotonicMS != c.Anchor {
			return cursor{}, errInvalid
		}
		c.Last, c.Elapsed = e.Sequence, e.MonotonicMS
	}
	if c.First == prev.Last+1 && prev.Last > 0 && (c.Anchor != prev.Anchor || first.MonotonicMS < prev.Elapsed) {
		return cursor{}, errInvalid
	}
	return c, nil
}

// Append accepts one ordered batch. An exact retry of a pending batch or
// one of the last 128 acknowledged batches needs no additional write.
func (j *Journal) Append(events []usage.Event) error {
	_, err := j.appendWithHead(context.Background(), events)
	return err
}

// Snapshot the original head under the same lock as the capacity check.
// Recovery may free that slot only. A replacement head belongs to a later call.
func (j *Journal) appendWithHead(ctx context.Context, events []usage.Event) (int64, error) {
	if err := j.lockContext(ctx); err != nil {
		return 0, err
	}
	defer j.unlock()
	err := j.appendLocked(events)
	if errors.Is(err, ErrFull) && len(j.pending) > 0 {
		return j.pending[0].Last, err
	}
	return 0, err
}

// Called under the journal lock. Only the next sequence or an exact replay
// can proceed. Live observations also check this before sampling the clock.
func (j *Journal) checkPosition(c cursor) error {
	if c.First < j.ack.First {
		history := j.ack.History
		if len(history) == 0 || c.Last < history[0].First {
			return ErrRetryExpired
		}
		if !slices.Contains(history, batchDigest{c.First, c.Digest}) {
			return errInvalid
		}
		return nil
	}
	if c.First == j.tail().Last+1 || c == j.ack.cursor || slices.Contains(j.pending, c) {
		return nil
	}
	return errInvalid
}

func (j *Journal) appendLocked(events []usage.Event) error {
	if j.failed {
		return errStorage
	}
	if len(events) > 256 {
		return errInvalid
	}
	for _, e := range events {
		if usage.Validate(e) != nil {
			return errInvalid
		}
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return errInvalid
	}
	c, err := j.describe(events, raw)
	if err != nil {
		return err
	}
	if err := j.checkPosition(c); err != nil {
		return err
	}
	if c.First <= j.ack.Last {
		return nil
	}
	if c.First <= j.tail().Last {
		_, err := j.pendingBody(c)
		if err == nil && j.legacyTail {
			if err = j.ensureReserve(); err == nil {
				body, _ := json.Marshal(j.ack)
				err = j.save(checkpoint, body)
			}
			if errors.Is(err, errStorage) {
				// An interrupted migration may leave staging behind. Only
				// recovery can authorize another delivery from this volume.
				j.failLocked()
			}
			j.legacyTail = err != nil
		}
		return err
	}
	if len(j.pending) >= maxBatches {
		return ErrFull
	}
	if j.fresh {
		// Only a validated, gap-free first append can bind this volume.
		empty := j.ack.cursor
		j.ack.Tail = &empty
		initial, _ := json.Marshal(j.ack)
		if err := j.save(checkpoint, initial); err != nil {
			j.failLocked()
			return err
		}
		j.fresh = false
	}
	err = j.ensureReserve()
	if err == nil {
		err = j.save(c.file(), raw)
	}
	if err != nil {
		if !errors.Is(err, ErrFull) {
			j.failLocked()
		}
		return err
	}
	// Accept only after both the batch and the checkpoint naming its
	// digest are durable. Never advance this commitment on an exact replay.
	j.ack.Tail = &c
	committed, _ := json.Marshal(j.ack)
	if err := j.save(checkpoint, committed); err != nil {
		j.failLocked()
		return err
	}
	j.legacyTail = false
	j.pending = append(j.pending, c)
	return nil
}

// Forward journals one batch and delivers through that batch only. A retry
// must not lose its checkpoint to a later batch whose delivery could fail.
// Empty input drains all pending batches. On error, retain the input upstream
// and retry with the same batch.
func (j *Journal) Forward(ctx context.Context, s *Sender, events []usage.Event) (int, error) {
	if len(events) == 0 {
		return j.Flush(ctx, s)
	}
	if err := j.lockContext(ctx); err != nil {
		return 0, err
	}
	valid := s != nil && s.worker == j.ack.Worker
	j.unlock()
	if !valid {
		return 0, errInvalid
	}
	drained := 0
	head, err := j.appendWithHead(ctx, events)
	if errors.Is(err, ErrFull) && head > 0 {
		// Free one slot before retrying Append so a later delivery failure
		// cannot strand new evidence outside the journal.
		drained, err = j.flush(ctx, s.destination(), head)
		if err == nil {
			_, err = j.appendWithHead(ctx, events)
		}
	}
	if err != nil {
		return drained, err
	}
	n, err := j.flush(ctx, s.destination(), events[len(events)-1].Sequence)
	return drained + n, err
}

// Flush sends the batches pending at entry in order. Concurrent appends
// remain available for the next flush. Only a 204 advances the checkpoint.
// If the server committed but its reply was lost, retry the identical bytes.
func (j *Journal) Flush(ctx context.Context, s *Sender) (int, error) {
	// Bound this call before waiting. Other deliveries may advance the
	// checkpoint while we wait, but appends cannot extend this snapshot.
	if err := j.lockContext(ctx); err != nil {
		return 0, err
	}
	through := j.tail().Last
	j.unlock()
	return j.flush(ctx, s.destination(), through)
}

func (j *Journal) pendingBody(c cursor) ([]byte, error) {
	body, err := j.load(c.file())
	if err != nil || sha256.Sum256(body) != c.Digest {
		j.failLocked()
		return nil, errStorage
	}
	return body, nil
}

// Both transports acknowledge only after committing the exact batch. Keep
// checkpoint ordering and disk-pressure recovery identical across the hops.
type destination struct {
	worker string
	send   func(context.Context, []byte) error
}

func (s *Sender) destination() destination {
	if s == nil {
		return destination{}
	}
	return destination{s.worker, s.send}
}

func (j *Journal) checkDeliveryLocked(ctx context.Context, s destination) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if j.failed {
		return errStorage
	}
	if s.send == nil || s.worker != j.ack.Worker {
		return errInvalid
	}
	return nil
}

func (j *Journal) dropStaged() error {
	if j.staged {
		if j.root.Remove(staging) != nil {
			return errStorage
		}
		j.staged = false
	}
	return nil
}

// Under the delivery gate, a staged checkpoint from an interrupted POST
// is never authoritative. Recovery also discards it on reopen.
func (j *Journal) prepareDelivery(c cursor) error {
	if err := j.dropStaged(); err != nil {
		return err
	}
	err := j.ensureReserve()
	if !errors.Is(err, ErrFull) {
		return err
	}
	// A legacy journal or an interrupted checkpoint retry may have room
	// for the exact acknowledgment but not another full emergency reserve.
	raw, _ := json.Marshal(j.ack.advance(c))
	if err := j.save(staging, raw); err != nil {
		if errors.Is(err, ErrFull) {
			return fmt.Errorf("%w: free space for the next checkpoint", err)
		}
		return err
	}
	j.staged = true
	return nil
}

func (j *Journal) commitDelivery(ack acknowledgment) error {
	// Concurrent appends may have extended the tail during normal delivery.
	raw, _ := json.Marshal(ack)
	if !j.staged {
		return j.save(checkpoint, raw)
	}
	// The provisional file was on disk while we waited for the collector.
	// Never unlink evidence unless the exact acknowledgment is durable.
	stored, err := j.load(staging)
	if err != nil || !bytes.Equal(stored, raw) || j.root.Rename(staging, checkpoint) != nil || j.lock.Sync() != nil {
		return errStorage
	}
	j.staged = false
	return nil
}

func (j *Journal) flush(ctx context.Context, s destination, through int64) (int, error) {
	// Append has already verified the exact payload and retry history.
	// A later in-flight POST cannot change a durable acknowledgment.
	for {
		if err := j.lockContext(ctx); err != nil {
			return 0, err
		}
		err := j.checkDeliveryLocked(ctx, s)
		acknowledged := j.ack.Last >= through
		advanced := j.advanced
		j.unlock()
		if err != nil || acknowledged {
			return 0, err
		}
		select {
		case j.delivery <- struct{}{}:
			defer func() { <-j.delivery }()
		case <-advanced:
			continue
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		break
	}
	if err := j.lockContext(ctx); err != nil {
		return 0, err
	}
	locked := true
	defer func() {
		if locked {
			j.unlock()
		}
	}()
	// Close or cancellation may have won while we waited.
	if err := j.checkDeliveryLocked(ctx, s); err != nil {
		return 0, err
	}
	n := 0
	for range len(j.pending) {
		if j.ack.Last >= through {
			break
		}
		if err := ctx.Err(); err != nil {
			return n, err
		}
		c := j.pending[0]
		body, err := j.pendingBody(c)
		if err != nil {
			return n, err
		}
		if err := j.prepareDelivery(c); err != nil {
			if errors.Is(err, errStorage) {
				j.failLocked()
			}
			return n, err
		}
		// The gate protects the head. Close can release the directory
		// to another handle while we send.
		locked = false
		j.unlock()
		if err = s.send(ctx, body); err != nil {
			return n, err
		}
		j.mu <- struct{}{}
		locked = true
		if j.failed {
			return n, errStorage
		}
		ack := j.ack.advance(c)
		if j.commitDelivery(ack) != nil || j.root.Remove(c.file()) != nil || j.lock.Sync() != nil {
			j.failLocked()
			return n, errStorage
		}
		j.legacyTail = false
		j.ack = ack
		close(j.advanced)
		j.advanced = make(chan struct{})
		j.pending = j.pending[1:]
		n += int(c.Last - c.First + 1)
	}
	return n, nil
}
