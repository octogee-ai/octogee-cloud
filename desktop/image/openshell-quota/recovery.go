package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
)

// One quota process serializes creates per engine. Record the in-flight
// workload before contacting Docker. A lost reply or process restart must
// leave the slot unresolved until an operator reconciles the engine.
type pending struct {
	Workspace string `json:"workspace"`
	Sandbox   string `json:"sandbox"`
}

// systemd parses a leading priority on stderr. Keep the prefix first, with
// no timestamp, so journalctl -p err includes admission failures.
var reservationLog = log.New(os.Stderr, "<3>openshell_quota_reservation ", 0)

const markerName = "pending.json"

// A live create holds the directory lock. It is only a health signal: the
// durable marker, never the lock or elapsed time, determines admission.
func checkReservation(dir string) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := syscall.Flock(int(parent.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil
		}
		return err
	}
	path := filepath.Join(dir, markerName)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("unresolved Docker create, reconcile %s before admitting workloads", path)
}

type reservation struct {
	parent *os.File
	path   string
}

func beginCreate(dir string, item pending) (*reservation, error) {
	parent, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	marker := &reservation{parent, filepath.Join(dir, markerName)}
	if err := marker.persist(item); err != nil {
		parent.Close()
		return nil, fmt.Errorf("cannot reserve workload, check for unresolved create: %w", err)
	}
	return marker, nil
}

func (m *reservation) persist(item pending) error {
	if err := syscall.Flock(int(m.parent.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	f, err := os.OpenFile(m.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(item)
	if err == nil {
		err = f.Sync()
	}
	// Some filesystems report a delayed write failure on close.
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return m.parent.Sync()
}

// Capture only the final HTTP status for a non-streaming container create.
type createReply struct {
	http.ResponseWriter
	status int
}

func (r *createReply) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (r *createReply) WriteHeader(status int) {
	if status >= 200 && r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *createReply) finish(marker *reservation) {
	defer marker.parent.Close()
	switch r.status {
	case http.StatusCreated, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		if err := os.Remove(marker.path); err != nil {
			reservationLog.Printf("cannot release workload reservation: %v", err)
		} else if err := marker.parent.Sync(); err != nil {
			reservationLog.Printf("cannot sync workload reservation removal: %v", err)
		}
	default:
		reservationLog.Printf("unresolved Docker create (HTTP %d), reconcile %s before admitting workloads", r.status, marker.path)
	}
}
