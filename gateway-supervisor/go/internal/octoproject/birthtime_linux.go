package octoproject

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const (
	atEmptyPath = 0x1000
	statxBtime  = 0x0800
)

func fileBirthtimeNs(f *os.File) (int64, error) {
	var stx [32]uint64
	var empty [1]byte
	_, _, errno := syscall.Syscall6(
		sysStatx,
		f.Fd(),
		uintptr(unsafe.Pointer(&empty[0])),
		atEmptyPath,
		statxBtime,
		uintptr(unsafe.Pointer(&stx[0])),
		0,
	)
	if errno != 0 {
		return 0, errno
	}
	mask := *(*uint32)(unsafe.Pointer(&stx[0]))
	if mask&statxBtime == 0 {
		return 0, errors.New("birthtime unavailable")
	}
	sec := *(*int64)(unsafe.Add(unsafe.Pointer(&stx[0]), 0x50))
	nsec := *(*uint32)(unsafe.Add(unsafe.Pointer(&stx[0]), 0x58))
	return sec*1_000_000_000 + int64(nsec), nil
}

func statCtimeEqual(a, b *syscall.Stat_t) bool {
	return a.Ctim == b.Ctim
}
