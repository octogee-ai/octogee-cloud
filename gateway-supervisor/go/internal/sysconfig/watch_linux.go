package sysconfig

import (
	"bytes"
	"os"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

type linuxDirWatch struct {
	mu     sync.Mutex
	closed bool
	fd     int
	wd     uint32
	epfd   int
	pipeR  int
	pipeW  int
	doneCh chan struct{}
}

func defaultWatchDir(directory, basename string, onChange func()) (WatchHandle, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	mask := uint32(syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO | syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM)
	wd, err := syscall.InotifyAddWatch(fd, directory, mask)
	if err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	var pipeFds [2]int
	if err := syscall.Pipe2(pipeFds[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return nil, err
	}
	evInotify := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}
	if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &evInotify); err != nil {
		_ = syscall.Close(pipeFds[0])
		_ = syscall.Close(pipeFds[1])
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return nil, err
	}
	evPipe := syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(pipeFds[0])}
	if err := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, pipeFds[0], &evPipe); err != nil {
		_ = syscall.Close(pipeFds[0])
		_ = syscall.Close(pipeFds[1])
		_ = syscall.Close(epfd)
		_ = syscall.Close(fd)
		return nil, err
	}
	w := &linuxDirWatch{
		fd:     fd,
		wd:     uint32(wd),
		epfd:   epfd,
		pipeR:  pipeFds[0],
		pipeW:  pipeFds[1],
		doneCh: make(chan struct{}),
	}
	go w.loop(basename, onChange)
	return w, nil
}

func (w *linuxDirWatch) loop(basename string, onChange func()) {
	defer close(w.doneCh)
	events := make([]syscall.EpollEvent, 4)
	buf := make([]byte, 4096)
	eventSize := int(unsafe.Sizeof(syscall.InotifyEvent{}))
	for {
		n, err := syscall.EpollWait(w.epfd, events, -1)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return
		}
		stop := false
		readInotify := false
		for i := 0; i < n; i++ {
			if int(events[i].Fd) == w.pipeR {
				stop = true
			} else if int(events[i].Fd) == w.fd {
				readInotify = true
			}
		}
		if stop {
			return
		}
		if !readInotify {
			continue
		}
		for {
			nr, rErr := syscall.Read(w.fd, buf)
			if nr <= 0 {
				if rErr == syscall.EAGAIN || rErr == syscall.EWOULDBLOCK {
					break
				}
				return
			}
			offset := 0
			matched := false
			for offset+eventSize <= nr {
				ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[offset]))
				nameLen := int(ev.Len)
				name := ""
				if nameLen > 0 && offset+eventSize+nameLen <= nr {
					rawName := buf[offset+eventSize : offset+eventSize+nameLen]
					if idx := bytes.IndexByte(rawName, 0); idx >= 0 {
						rawName = rawName[:idx]
					}
					name = string(rawName)
				}
				if name == "" || name == basename || strings.HasPrefix(name, basename+".") {
					matched = true
				}
				offset += eventSize + nameLen
			}
			if matched {
				onChange()
			}
		}
	}
}

func (w *linuxDirWatch) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	_, _ = syscall.Write(w.pipeW, []byte{1})
	w.mu.Unlock()
	<-w.doneCh
	_, _ = syscall.InotifyRmWatch(w.fd, w.wd)
	_ = syscall.Close(w.pipeW)
	_ = syscall.Close(w.pipeR)
	_ = syscall.Close(w.epfd)
	_ = syscall.Close(w.fd)
	return nil
}

var _ = os.ErrClosed
