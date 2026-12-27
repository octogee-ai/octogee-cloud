package provisioner

import "golang.org/x/sys/unix"

func publishNewStore(from, to int, name string) error {
	return unix.RenameatxNp(from, name, to, name, unix.RENAME_EXCL)
}

func childStagePath(dir string) string { return dir }
