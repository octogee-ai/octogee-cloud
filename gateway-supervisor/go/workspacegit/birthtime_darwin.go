package workspacegit

import (
	"os"
	"syscall"
)

func fileBirthtimeNs(f *os.File) (int64, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	return st.Birthtimespec.Sec*1_000_000_000 + st.Birthtimespec.Nsec, nil
}

func ChangeTime(st *syscall.Stat_t) syscall.Timespec {
	return st.Ctimespec
}
