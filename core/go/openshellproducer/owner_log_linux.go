package openshellproducer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"syscall"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

// Bound the private TEST ledger. Do not roll to an invented boot or evict
// prior attempts. Reserve enough space for all accepted activities to stop.
const maxRecords = 100000
const maxRecordBytes = 16 << 10
const ledgerHead = "head"
const ledgerScratch = ".head.new"
const ledgerEvents = "events"

// Legacy owners ignore unknown JSON fields. Require a distinct on-disk
// format while pending observations exist so downgrade cannot erase them.
const stagedHeader = "openshell-pending-v1\n"

// A reader unaware of a speculative tail must fail closed rather than
// silently treating its reservation time as a confirmed dispatch clock.
const intentHeader = "openshell-intent-v1\n"

// Readers that do not understand withdrawal generations must not
// accept a stale direct callback after a same-boot restart.
const withdrawalHeader = "openshell-withdrawal-v1\n"

type ownerRecord struct {
	Change  Confirmation
	Binding pool.Placement
}
type recordIndex struct {
	End int64
	Sum [32]byte
}

// The atomic head holds the newest confirmation. Before advancing it,
// append its exact bytes to the history file and sync. On a crash the
// only permitted uncommitted suffix is a prefix of the current head.
type ownerHead struct {
	Worker, Boot string
	Count        int64
	// Offset is committed before the first Witness returns, even when
	// no confirmation or placement has been committed yet.
	Offset     int64  `json:"offset,omitempty"`
	Withdrawal uint64 `json:"withdrawal,omitempty"` // only for Count+len(Pending)+1
	Digest     [32]byte
	Last       ownerRecord
	Pending    []Confirmation `json:"pending,omitempty"`
	intent     bool           // encoded by intentHeader, applies only to the last pending entry
}

func (o *Owner) recover(ctx context.Context) error {
	names, err := o.lock.Readdirnames(4)
	if err != nil && err != io.EOF {
		return errStorage
	}
	for _, name := range names {
		if name != ledgerHead && name != ledgerScratch && name != ledgerEvents {
			return errStorage
		}
		st, err := o.root.Lstat(name)
		if err != nil || name == ledgerScratch && st.Size() > maxBody+sha256.Size || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || st.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errStorage
		}
	}
	// No event file or prior head can precede the initial checkpoint.
	// Only the live writer may discard this sole, validated scratch file
	// under the exclusive directory lock. Missing heads otherwise fail.
	if o.history != nil && len(names) == 1 && names[0] == ledgerScratch {
		if o.root.Remove(ledgerScratch) != nil || o.lock.Sync() != nil {
			return errStorage
		}
		names = nil
	}
	if len(names) == 0 {
		if o.history == nil {
			return errStorage
		}
		o.head = ownerHead{Worker: o.cfg.WorkerID, Boot: o.cfg.BootID}
		if err := o.publish(o.head); err != nil {
			return err
		}
	} else {
		body, err := loadPrivate(o.root, ledgerHead)
		body, withdrawn := bytes.CutPrefix(body, []byte(withdrawalHeader))
		body, staged := bytes.CutPrefix(body, []byte(stagedHeader))
		if !staged {
			body, o.head.intent = bytes.CutPrefix(body, []byte(intentHeader))
		}
		if err != nil || json.Unmarshal(body, &o.head) != nil || withdrawn != (o.head.Withdrawal != 0) || withdrawn && o.head.intent ||
			(staged || o.head.intent) != (len(o.head.Pending) > 0) ||
			o.head.intent && !isOpening(o.head.Pending[len(o.head.Pending)-1].Kind) ||
			o.head.Worker != o.cfg.WorkerID || o.head.Boot != o.cfg.BootID || o.head.Count < 0 || o.head.Count > maxRecords {
			return errStorage
		}
		if err := o.root.Remove(ledgerScratch); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errStorage
		}
	}
	// Older heads have no stored offset. For a nonempty log the
	// first record still establishes it and all others must agree.
	o.syncWithdrawal(o.head)
	o.state.offset = o.head.Offset
	mode := os.O_RDWR | syscall.O_NOFOLLOW
	if o.head.Count == 0 {
		mode |= os.O_CREATE
	}
	o.events, err = o.root.OpenFile(ledgerEvents, mode, 0600)
	if err != nil || o.events.Sync() != nil || o.lock.Sync() != nil {
		return errStorage
	}
	reader := bufio.NewReaderSize(o.events, maxRecordBytes)
	var digest [32]byte
	for seq := int64(1); seq < o.head.Count; seq++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := reader.ReadSlice('\n')
		var r ownerRecord
		if err != nil || json.Unmarshal(b, &r) != nil || o.state.apply(o.cfg, r, seq) != nil {
			return errStorage
		}
		digest = chain(digest, b)
		o.addIndex(b)
	}
	if digest != o.head.Digest {
		return errStorage
	}
	var tail []byte
	if o.head.Count > 0 {
		if err := o.state.apply(o.cfg, o.head.Last, o.head.Count); err != nil {
			return errStorage
		}
		tail, err = encodedRecord(o.head.Last)
		if err != nil {
			return errStorage
		}
	}
	if o.head.Count > 0 || o.head.Offset != 0 || len(o.head.Pending) > 0 {
		elapsed, offset, err := clockReader(linuxClock).sample()
		if err != nil || o.state.elapsed > elapsed || !matchesClock(o.state.offset, offset) {
			return ErrClockOffset
		}
		if len(o.head.Pending) > 0 && (o.head.Offset == 0 || o.validatePending(o.head.Pending, elapsed) != nil) {
			return errStorage
		}
	}
	suffix, err := io.ReadAll(io.LimitReader(reader, maxRecordBytes+1))
	if err != nil || !bytes.HasPrefix(tail, suffix) {
		return errStorage
	}
	return ctx.Err()
}

func chain(prev [32]byte, b []byte) [32]byte {
	h := sha256.New()
	h.Write(prev[:])
	h.Write(b)
	return [32]byte(h.Sum(nil))
}

func encodedRecord(r ownerRecord) ([]byte, error) {
	b, err := json.Marshal(r)
	if err != nil || len(b) >= maxRecordBytes {
		return nil, errInvalid
	}
	return append(b, '\n'), nil
}

func (o *Owner) publish(h ownerHead) error {
	b, err := json.Marshal(h)
	if h.intent {
		b = append([]byte(intentHeader), b...)
	} else if len(h.Pending) > 0 {
		b = append([]byte(stagedHeader), b...)
	}
	if h.Withdrawal != 0 {
		b = append([]byte(withdrawalHeader), b...)
	}
	if err != nil || len(b) > maxBody || writePrivate(o.root, o.lock, ledgerScratch, ledgerHead, b) != nil {
		return errStorage
	}
	o.syncWithdrawal(h)
	o.dispatchDirty = false
	return nil
}

func (o *Owner) end(n int) int64 {
	if n == 0 {
		return 0
	}
	return o.index[n-1].End
}
func (o *Owner) addIndex(b []byte) {
	o.index = append(o.index, recordIndex{End: o.end(len(o.index)) + int64(len(b)), Sum: sha256.Sum256(b)})
}

func (o *Owner) append(r ownerRecord) error {
	if _, err := encodedRecord(r); err != nil {
		return err
	}
	next := o.head
	// Recheck after the independent lookup. Stage can run concurrently
	// with it, and a confirmation must never replace an observed fact.
	if !o.accepts(r.Change) {
		return errInvalid
	}
	if len(next.Pending) > 0 {
		next.Pending = next.Pending[1:]
	} else {
		next.Withdrawal = 0
	}
	next.Count++
	next.Last = r
	if next.Count > maxRecords || isOpening(r.Change.Kind) && o.status().AvailableStarts <= 0 {
		return ErrFull
	}
	if err := o.state.apply(o.cfg, r, next.Count); err != nil {
		return err
	}
	next.Offset = o.state.offset
	// Any persistence failure poisons the handle, including the ambiguous
	// interval between checkpoint rename and directory sync.
	if o.head.Count != 0 {
		b, err := encodedRecord(o.head.Last)
		if err != nil {
			return o.stop(errStorage)
		}
		if _, err = o.events.WriteAt(b, o.end(len(o.index))); err != nil || o.events.Sync() != nil {
			return o.stop(errStorage)
		}
		next.Digest = chain(next.Digest, b)
		o.addIndex(b)
	}
	if err := o.publish(next); err != nil {
		return o.stop(err)
	}
	o.head = next
	delete(o.issued, next.Count)
	close(o.notify)
	o.notify = make(chan struct{})
	return nil
}

func (o *Owner) read(seq int64) (ownerRecord, error) {
	if seq == o.head.Count {
		return o.head.Last, nil
	}
	idx := o.index[seq-1]
	start := o.end(int(seq) - 1)
	b := make([]byte, idx.End-start)
	var r ownerRecord
	if _, err := o.events.ReadAt(b, start); err != nil || sha256.Sum256(b) != idx.Sum || json.Unmarshal(b, &r) != nil {
		return ownerRecord{}, errStorage
	}
	return r, nil
}
