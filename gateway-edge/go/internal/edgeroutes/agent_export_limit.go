package edgeroutes

import (
	"context"
	"sync"
	"time"
)

var (
	errExportUserBusy    = &AgentImportError{Code: "export_busy", Message: "Another export from your account is still running. Wait for it to finish, then try again."}
	errExportGatewayBusy = &AgentImportError{Code: "export_busy", Message: "Exports are busy right now. Try again in a minute."}
)

type exportLimiter struct {
	mu    sync.Mutex
	users map[string]bool
	slots chan struct{}
	wait  time.Duration
}

func newExportLimiter(capacity int, wait time.Duration) *exportLimiter {
	return &exportLimiter{users: map[string]bool{}, slots: make(chan struct{}, capacity), wait: wait}
}

func (l *exportLimiter) acquire(ctx context.Context, uid string) (func(), error) {
	l.mu.Lock()
	if l.users[uid] {
		l.mu.Unlock()
		return nil, errExportUserBusy
	}
	l.users[uid] = true
	l.mu.Unlock()
	leave := func() {
		l.mu.Lock()
		delete(l.users, uid)
		l.mu.Unlock()
	}
	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case l.slots <- struct{}{}:
		return func() {
			<-l.slots
			leave()
		}, nil
	case <-timer.C:
		leave()
		return nil, errExportGatewayBusy
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}
