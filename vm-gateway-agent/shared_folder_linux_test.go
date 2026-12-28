package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func grantedUIDs(t *testing.T, path, attribute string) map[uint32]uint16 {
	t.Helper()
	raw := make([]byte, 256)
	n, err := syscall.Getxattr(path, attribute, raw)
	if err != nil {
		t.Fatalf("%s of %s: %v", attribute, path, err)
	}
	named, mask := map[uint32]uint16{}, uint16(0)
	for entry := raw[4:n]; len(entry) >= 8; entry = entry[8:] {
		switch perm := binary.LittleEndian.Uint16(entry[2:]); binary.LittleEndian.Uint16(entry) {
		case 0x02:
			named[binary.LittleEndian.Uint32(entry[4:])] = perm
		case 0x10:
			mask = perm
		}
	}
	for uid := range named {
		named[uid] &= mask
	}
	return named
}

func TestTheDesktopAndTheGatewayCanEditEachOthersNewDocuments(t *testing.T) {
	documents := t.TempDir()
	existing := filepath.Join(documents, "projects", "notes")
	if err := os.MkdirAll(existing, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := shareNewEntries(documents, GatewayUID, DesktopUID); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(documents, "new-folder")
	if err := os.Mkdir(created, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{documents, existing, created} {
		file := filepath.Join(dir, "draft.md")
		if err := os.WriteFile(file, []byte("draft"), 0o666); err != nil {
			t.Fatal(err)
		}
		granted := grantedUIDs(t, file, "system.posix_acl_access")
		for _, uid := range []uint32{GatewayUID, DesktopUID} {
			if granted[uid]&6 != 6 {
				t.Errorf("user %d cannot edit %s: %v", uid, file, granted)
			}
		}
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Errorf("%s is open to everyone: %v", file, info.Mode())
		}
	}
}

func TestSharingDoesNotFollowLinksOutOfDocuments(t *testing.T) {
	documents, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(documents, "link")); err != nil {
		t.Fatal(err)
	}
	if err := shareNewEntries(documents, GatewayUID, DesktopUID); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 256)
	if n, err := syscall.Getxattr(outside, defaultACLAttribute, raw); err == nil && !bytes.Equal(raw[:n], nil) {
		t.Fatal("a link in Documents opened a folder outside it")
	}
}
