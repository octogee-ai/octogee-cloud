package sysconfig

import (
	"sync"
	"syscall"
)

type darwinDirWatch struct {
	mu     sync.Mutex
	closed bool
	kq     int
	dirFD  int
	doneCh chan struct{}
}

func defaultWatchDir(directory, _ string, onChange func()) (WatchHandle, error) {
	dirFD, err := syscall.Open(directory, syscall.O_RDONLY|syscall.O_EVTONLY, 0)
	if err != nil {
		return nil, err
	}
	kq, err := syscall.Kqueue()
	if err != nil {
		_ = syscall.Close(dirFD)
		return nil, err
	}
	w := &darwinDirWatch{
		kq:     kq,
		dirFD:  dirFD,
		doneCh: make(chan struct{}),
	}
	go w.loop(onChange)
	return w, nil
}

func (w *darwinDirWatch) loop(onChange func()) {
	defer close(w.doneCh)
	changes := []syscall.Kevent_t{
		{
			Ident:  uint64(w.dirFD),
			Filter: syscall.EVFILT_VNODE,
			Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
			Fflags: syscall.NOTE_WRITE | syscall.NOTE_RENAME | syscall.NOTE_DELETE | syscall.NOTE_EXTEND,
		},
	}
	events := make([]syscall.Kevent_t, 4)
	for {
		n, err := syscall.Kevent(w.kq, changes, events, nil)
		changes = nil
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return
		}
		if n > 0 {
			onChange()
		}
	}
}

func (w *darwinDirWatch) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	_ = syscall.Close(w.kq)
	_ = syscall.Close(w.dirFD)
	w.mu.Unlock()
	<-w.doneCh
	return nil
}
