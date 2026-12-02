//go:build unix

package app

import (
	"os"
	"syscall"
)

// fileIdentity returns the device and inode of info, which survive rename-based rotation.
func fileIdentity(info os.FileInfo) (device, inode uint64, ok bool) {
	stat, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, 0, false
	}
	return uint64(stat.Dev), stat.Ino, true //nolint:unconvert // field widths differ by platform
}
