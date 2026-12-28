package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"
)

const defaultACLAttribute = "system.posix_acl_default"

// defaultACL encodes the kernel's posix_acl_xattr format: new entries stay open
// to each uid whoever creates them.
func defaultACL(uids ...uint32) []byte {
	const (
		ownerTag, userTag, groupTag, maskTag, otherTag = 0x01, 0x02, 0x04, 0x10, 0x20
		noID                                           = 0xffffffff
	)
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	add := func(tag, perm uint16, id uint32) {
		acl = binary.LittleEndian.AppendUint16(acl, tag)
		acl = binary.LittleEndian.AppendUint16(acl, perm)
		acl = binary.LittleEndian.AppendUint32(acl, id)
	}
	add(ownerTag, 7, noID)
	for _, uid := range uids {
		add(userTag, 7, uid)
	}
	add(groupTag, 7, noID)
	add(maskTag, 7, noID)
	add(otherTag, 0, noID)
	return acl
}

// shareNewEntries lets both users edit what the other one creates in the folder.
// The root is marked last, so an interrupted walk runs again.
func shareNewEntries(path string, first, second int) error {
	acl := defaultACL(uint32(min(first, second)), uint32(max(first, second)))
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return shareDirectory(root, acl, true)
}

func shareDirectory(root *os.Root, acl []byte, top bool) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	self := fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	if top {
		current := make([]byte, len(acl)+1)
		if n, err := syscall.Getxattr(self, defaultACLAttribute, current); err == nil && bytes.Equal(current[:n], acl) {
			return nil
		}
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child, err := root.OpenRoot(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = shareDirectory(child, acl, false)
		_ = child.Close()
		if err != nil {
			return err
		}
	}
	return syscall.Setxattr(self, defaultACLAttribute, acl, 0)
}
