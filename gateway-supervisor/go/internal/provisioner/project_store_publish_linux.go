package provisioner

import "golang.org/x/sys/unix"

func publishNewStore(from, to int, name string) error {
	return unix.Renameat2(from, name, to, name, unix.RENAME_NOREPLACE)
}

// ExtraFiles passes the locked directory as descriptor 3 in the native CLI.
func childStagePath(string) string { return "/proc/self/fd/3" }
