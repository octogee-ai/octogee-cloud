package provisioner

import "golang.org/x/sys/unix"

func publishNewStore(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
