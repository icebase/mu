//go:build !unix

package app

import "os"

// fileIdentity is unavailable here; rotation is detected from size and content only.
func fileIdentity(os.FileInfo) (device, inode uint64, ok bool) { return 0, 0, false }
