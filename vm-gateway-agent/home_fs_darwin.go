//go:build darwin

package main

import (
	"os"
	"syscall"
	"time"
)

func fileStatMeta(info os.FileInfo) (uid, gid int, mode os.FileMode, atime, mtime time.Time) {
	st := info.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid), info.Mode() & 0o7777,
		time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec),
		time.Unix(st.Mtimespec.Sec, st.Mtimespec.Nsec)
}
