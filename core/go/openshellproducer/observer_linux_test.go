package openshellproducer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func sourceSocket(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	path := filepath.Join(privateDir(t), "observations")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	return listener, path
}

func TestLiveReplay(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged observer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	uid := uint32(os.Geteuid())
	sourceDir, queue := privateDir(t), privateDir(t)
	source, err := OpenSource(sourceDir, "node")
	if err != nil {
		t.Fatal(err)
	}
	fact := Transition{TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 2, WorkloadID: "workload", SessionID: "session", AttemptID: "attempt", Kind: usage.SessionStart}
	first, err := source.Record(fact)
	if err != nil || first.Sequence != 1 || first.BootID == "" || first.WorkerID != "node" || first.UnixMS <= 0 {
		t.Fatal(first, err)
	}
	listener, path := sourceSocket(t)
	done := make(chan error, 1)
	deliver := func(src *Source) {
		go func() {
			conn, err := listener.AcceptUnix()
			if err == nil {
				defer conn.Close()
				err = src.Deliver(ctx, conn, uid)
			}
			done <- err
		}()
	}
	// Crash after the meter durably accepts, but before a source acknowledgment.
	deliver(source)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	var batch []usage.Event
	if err := json.NewDecoder(conn).Decode(&batch); err != nil || len(batch) != 1 || batch[0] != first {
		t.Fatal(err, batch)
	}
	meter, err := Open(queue, "node", first.BootID)
	if err != nil {
		t.Fatal(err)
	}
	if err := meter.Append(batch); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := <-done; err == nil {
		t.Fatal("lost reply accepted")
	}
	meter.Close()
	source.Close()
	source, err = OpenSource(sourceDir, "node")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	conflict := first
	conflict.TenantID = "unrelated"
	if source.Retry(conflict) == nil || source.Retry(first) != nil {
		t.Fatal("lost the original retry identity")
	}
	fact.Kind = usage.SessionStop
	second, err := source.Record(fact)
	if err != nil || second.Sequence != 2 || second.UnixMS-first.UnixMS != second.MonotonicMS-first.MonotonicMS {
		t.Fatal(second, err)
	}
	meter, err = Open(queue, "node", first.BootID)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	posted := make(chan usage.Event, 4)
	sender := deliverySender(t, func(w http.ResponseWriter, r *http.Request) {
		var events []usage.Event
		if err := json.NewDecoder(r.Body).Decode(&events); err != nil || len(events) != 1 {
			t.Error("body")
			w.WriteHeader(400)
			return
		}
		posted <- events[0]
		w.WriteHeader(204)
	})
	deliver(source)
	observed := make(chan error, 1)
	go func() { observed <- meter.Observe(ctx, sender, path, uid) }()
	for _, want := range []usage.Event{first, second} {
		select {
		case got := <-posted:
			if got != want {
				t.Fatal(got, want)
			}
		case err := <-observed:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	cancel()
	<-observed
	<-done
}

func TestLiveRejectsFalseEvidence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged observer")
	}
	uid := uint32(os.Geteuid())
	source, err := OpenSource(privateDir(t), "node")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	tr := Transition{TenantID: "owner", BuilderID: "builder", PlacementID: "lease", Epoch: 1, AttemptID: "a", Kind: usage.AllocationStart}
	if _, err = source.Record(tr); err == nil {
		t.Fatal("accepted an allocation")
	}
	tr.WorkloadID, tr.Kind = "x", usage.WorkloadStart
	e, err := source.Record(tr)
	if err != nil || e.Sequence != 1 {
		t.Fatal(e, err)
	}
	ln, path := sourceSocket(t)
	peerConn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	client, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := source.Deliver(t.Context(), client, uid+1); err != errInvalid {
		t.Fatal("unexpected peer authorization", err)
	}
	for _, kind := range []string{"uid", "path", "boot", "drift", "allocation", "worker", "gap", "future", "valid"} {
		t.Run(kind, func(t *testing.T) {
			row := e
			expected := uid
			ln, path := sourceSocket(t)
			switch kind {
			case "uid":
				expected++
			case "path":
				if err := os.Chmod(filepath.Dir(path), 0777); err != nil {
					t.Fatal(err)
				}
			case "boot":
				row.BootID = "old"
			case "drift":
				row.UnixMS -= 5000
			case "allocation":
				row.WorkloadID = ""
				row.Kind = usage.AllocationStart
			case "worker":
				row.WorkerID = "east"
			case "gap":
				row.Sequence++
			case "future":
				row.UnixMS += 10000
				row.MonotonicMS += 10000
			}
			meter, err := Open(privateDir(t), "node", e.BootID)
			if err != nil {
				t.Fatal(err)
			}
			defer meter.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- meter.receive(ctx, path, expected, make(chan struct{}, 1)) }()
			if kind == "path" || kind == "uid" {
				if err := <-done; err != errInvalid {
					t.Fatal("unsafe endpoint", err)
				}
				return
			}
			ln.SetDeadline(time.Now().Add(time.Second))
			c, err := ln.AcceptUnix()
			if err == nil {
				c.SetDeadline(time.Now().Add(time.Second))
				if err := json.NewEncoder(c).Encode([]usage.Event{row}); err == nil {
					var ack [32]byte
					_, err := io.ReadFull(c, ack[:])
					body, _ := json.Marshal([]usage.Event{row})
					if (kind == "valid") != (err == nil && ack == sha256.Sum256(body)) {
						t.Fatal("wrong receipt", err)
					}
				}
				c.Close()
			}
			<-done
			if (kind == "valid") != (len(meter.pending) == 1) {
				t.Fatalf("unexpected queue length %d", len(meter.pending))
			}
		})
	}
}
