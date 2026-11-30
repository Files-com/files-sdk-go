package file

import (
	"io/fs"
	"os"
	"path/filepath"
)

// sameStagedFile reports whether got, the file now at path, is the file
// expected was recorded from.
//
// Files are compared by the ID their volume gives them. NTFS, APFS and HFS+
// keep a file's ID for as long as the file exists. FAT32 and exFAT derive
// it from where the file's entry sits in its folder, so the ID changes when the
// file is renamed or moved, and another file can later get the same ID.
// Temporary downloads are renamed while they are staged (claimed, paused,
// resumed), so on such a volume a different ID does not mean the file was
// replaced, and the same ID would not prove it was not. There the comparison
// cannot tell, and a file of the same kind is accepted.
func sameStagedFile(expected fs.FileInfo, got fs.FileInfo, path destinationPath) bool {
	if expected == nil || got == nil || expected.Mode().Type() != got.Mode().Type() {
		return false
	}
	return os.SameFile(expected, got) || !path.keepsFileIDs()
}

// keepsFileIDs reports whether the volume that holds p keeps a file's ID across
// renames. The folder holding p is opened inside the caller-selected directory
// and asked. When it cannot be asked, the volume is assumed to keep IDs, so a
// different ID is still refused.
func (p destinationPath) keepsFileIDs() bool {
	folder, err := inRoot(p, func(root *os.Root) (*os.File, error) { return root.Open(filepath.Dir(p.name)) })
	if err != nil {
		return true
	}
	defer folder.Close()
	return volumeKeepsFileIDs(folder)
}
