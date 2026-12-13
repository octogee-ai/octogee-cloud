//go:build linux

package main

import (
	"os"
	"syscall"
	"time"
)

func fileStatMeta(info os.FileInfo) (uid, gid int, mode os.FileMode, atime, mtime time.Time) {
	st := info.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid), info.Mode() & 0o7777,
		time.Unix(st.Atim.Sec, st.Atim.Nsec),
		time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
}
