//go:build darwin || linux

// Command openshell-meter journals a trusted batch and drains acknowledged
// TEST observations. Optional Linux observer mode never reads stdin.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	producer "github.com/octogee-ai/octogee-cloud/core/go/openshellproducer"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const readinessDir = "/run/meter-ready"

type observerConfig struct {
	Sidecar   bool   `json:"sidecar,omitempty"`
	Readiness bool   `json:"readiness,omitempty"`
	Socket    string `json:"socket"`
	UID       uint32 `json:"uid"`
}

type config struct {
	Observer     *observerConfig `json:"observer,omitempty"`
	WorkerID     string          `json:"workerId"`
	BootID       string          `json:"bootId"`
	JournalDir   string          `json:"journalDir"`
	CAFile       string          `json:"caFile"`
	CertFile     string          `json:"certFile"`
	KeyFile      string          `json:"keyFile"`
	ServerSHA256 string          `json:"serverSHA256"`
}

var invalid = errors.New("invalid TEST meter configuration or input")
var errReadCA = errors.New("cannot read TEST meter CA")

func readBatch(r io.Reader) ([]usage.Event, error) {
	limited := &io.LimitedReader{R: r, N: (512 << 10) + 1}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	first, err := dec.Token()
	if err == io.EOF && limited.N > 0 {
		return nil, nil
	}
	if err != nil || first != json.Delim('[') {
		return nil, invalid
	}
	var rows []usage.Event
	for dec.More() {
		var e usage.Event
		if len(rows) == 256 || dec.Decode(&e) != nil {
			return nil, invalid
		}
		rows = append(rows, e)
	}
	last, err := dec.Token()
	if err != nil || last != json.Delim(']') || len(rows) == 0 || dec.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 {
		return nil, invalid
	}
	return rows, nil
}

func run(path string) error { return runInput(path, os.Stdin) }

func runInput(path string, input io.Reader) error {
	f, err := os.Open(path)
	if err != nil {
		return invalid
	}
	defer f.Close()
	var c config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return invalid
	}
	for _, path := range []string{c.JournalDir, c.CAFile, c.CertFile, c.KeyFile} {
		if !filepath.IsAbs(path) {
			return invalid
		}
	}
	if o := c.Observer; o != nil {
		if o.Sidecar {
			ip, err := netip.ParseAddr(os.Getenv("POD_IP"))
			node := os.Getenv("POD_NODE")
			if node == "" || node != os.Getenv("EXPECTED_NODE") || err != nil || !ip.Is4() || !ip.IsPrivate() || !o.Readiness {
				return invalid
			}
		}
		if !producer.ValidObserverSocket(o.Socket) || !producer.ValidPeerUID(o.UID) || o.UID == uint32(os.Geteuid()) {
			return invalid
		}
		shutdown, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err := c.collect(shutdown, nil)
		// NotifyContext records the signal as the cancellation cause.
		// A joined protocol or storage failure must still fail the unit.
		if shutdown.Err() == context.Canceled && (err == context.Canceled || err == context.Cause(shutdown)) {
			return nil
		}
		return err
	}
	rows, err := readBatch(input)
	if err != nil {
		return err
	}
	// Once input is complete, finish any durable append and unwind an
	// interrupted delivery through the ordinary sender and journal cleanup.
	shutdown, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return c.collect(shutdown, rows)
}

func (c config) collect(shutdown context.Context, rows []usage.Event) error {
	j, err := producer.Open(c.JournalDir, c.WorkerID, c.BootID)
	if err != nil {
		return err
	}
	defer j.Close()
	// Ingest completed input independently of network cancellation and
	// credential rotation. Forward recognizes an exact replay. Only a
	// full queue needs delivery to make room before the append can finish.
	var pending error
	if len(rows) > 0 {
		pending = j.Append(rows)
		if pending != nil && !errors.Is(pending, producer.ErrFull) {
			return pending
		}
	}
	if err := shutdown.Err(); err != nil {
		return errors.Join(pending, err)
	}
	sender, err := c.sender()
	if err != nil {
		return errors.Join(pending, err)
	}
	defer sender.Close()
	if o := c.Observer; o != nil {
		if o.Readiness {
			return j.ObserveWithReadiness(shutdown, sender, o.Socket, o.UID, readinessDir)
		}
		return j.Observe(shutdown, sender, o.Socket, o.UID)
	}
	ctx, cancel := context.WithTimeout(shutdown, time.Minute)
	defer cancel()
	n, err := j.Forward(ctx, sender, rows)
	if err != nil {
		return err
	}
	fmt.Printf("acknowledged %d TEST events\n", n)
	return nil
}

func (c config) sender() (*producer.Sender, error) {
	ca, err := os.ReadFile(c.CAFile)
	if err != nil {
		return nil, errReadCA
	}
	cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, invalid
	}
	if c.Observer != nil && c.Observer.Sidecar {
		return producer.NewSidecarSender(c.WorkerID, ca, cert, c.ServerSHA256, os.Getenv("POD_IP"))
	}
	return producer.NewSender(c.WorkerID, ca, cert, c.ServerSHA256)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: openshell-meter <config.json>")
		os.Exit(2)
	}
	if os.Args[1] == "ready" {
		if !producer.IntakeReady(readinessDir) {
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
