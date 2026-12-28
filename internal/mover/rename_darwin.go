//go:build darwin

package mover

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace atomically renames source while refusing to replace any
// existing destination entry, including a symlink. On volumes that do not
// support RENAME_EXCL (ExFAT, FAT32, SMB/NFS), it falls back to hard-link +
// unlink and finally Lstat + os.Rename.
func renameNoReplace(source, destination string) error {
	err := unix.RenamexNp(source, destination, unix.RENAME_EXCL)
	if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EOPNOTSUPP) {
		return err
	}
	if linkErr := os.Link(source, destination); linkErr == nil {
		if rmErr := os.Remove(source); rmErr != nil {
			_ = os.Remove(destination)
			return rmErr
		}
		return nil
	} else if !errors.Is(linkErr, unix.ENOTSUP) && !errors.Is(linkErr, unix.EOPNOTSUPP) && !errors.Is(linkErr, unix.EPERM) {
		return linkErr
	}
	if _, statErr := os.Lstat(destination); statErr == nil {
		return os.ErrExist
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	return os.Rename(source, destination)
}
