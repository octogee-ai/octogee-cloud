package openshellproducer

import (
	"context"
	"errors"
)

// Observe never falls back to an unauthenticated stream on another OS.
func (*Journal) Observe(context.Context, *Sender, string, uint32) error {
	return errors.New("live TEST observations require Linux")
}

func (j *Journal) ObserveWithReadiness(ctx context.Context, s *Sender, path string, uid uint32, _ string) error {
	return j.Observe(ctx, s, path, uid)
}

func IntakeReady(string) bool { return false }
