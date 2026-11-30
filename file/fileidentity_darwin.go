//go:build darwin

package file

import (
	"os"

	"golang.org/x/sys/unix"
)

// volumeKeepsFileIDs reports whether the volume holding f is APFS, HFS+ or NFS,
// which keep a file's ID for the file's whole life (NFS uses the server's file
// ID). FAT32 (msdos), exFAT and some network volumes give a renamed file a new
// ID.
func volumeKeepsFileIDs(f *os.File) bool {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &stat); err != nil {
		return true
	}
	switch unix.ByteSliceToString(stat.Fstypename[:]) {
	case "apfs", "hfs", "nfs":
		return true
	}
	return false
}
