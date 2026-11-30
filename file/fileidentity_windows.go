//go:build windows

package file

import (
	"os"

	"golang.org/x/sys/windows"
)

// volumeKeepsFileIDs reports whether the volume holding f can open a file by
// its ID, which only a volume that keeps a file's ID for the file's whole life
// can do: NTFS can, FAT32 and exFAT cannot.
func volumeKeepsFileIDs(f *os.File) bool {
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return true
	}
	return flags&windows.FILE_SUPPORTS_OPEN_BY_FILE_ID != 0
}
