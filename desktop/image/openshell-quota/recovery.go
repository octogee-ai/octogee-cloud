package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
)

// One quota process serializes creates per engine. Record the in-flight
// workload before contacting Docker. A lost reply or process restart must
// leave the slot unresolved until an operator reconciles the engine.
type pending struct {
	Workspace string `json:"workspace"`
	Sandbox   string `json:"sandbox"`
}

func beginCreate(dir string, data []byte) (string, error) {
	var item workload
	if err := json.Unmarshal(data, &item); err != nil {
		return "", err
	}
	workspace, err := item.workspace()
	if err != nil || workspace == "" {
		return "", err
	}
	path := filepath.Join(dir, "pending.json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", fmt.Errorf("cannot reserve workload, check for unresolved create: %w", err)
	}
	err = json.NewEncoder(f).Encode(pending{workspace, item.Labels[sandboxKey]})
	if err == nil {
		err = f.Sync()
	}
	// Some filesystems report a delayed write failure on close.
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	if err := parent.Sync(); err != nil {
		return "", err
	}
	return path, nil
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

func (r *createReply) finish(path string) {
	switch r.status {
	case http.StatusCreated, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
		if err := os.Remove(path); err != nil {
			log.Printf("cannot release workload reservation: %v", err)
		}
	default:
		log.Printf("unresolved Docker create (HTTP %d), reconcile %s before admitting workloads", r.status, path)
	}
}
