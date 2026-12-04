//go:build linux

package fsmount

import (
	"os"
	"path/filepath"
)

// replaceDurably renames from over to, then writes the new name to the disk
// by syncing the folder. err is the rename's failure, and syncErr the sync's,
// after which the file is in place but its new name may not last.
func replaceDurably(from, to string) (syncErr error, err error) {
	if err := os.Rename(from, to); err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(to))
	if err != nil {
		return err, nil
	}
	defer dir.Close()
	return dir.Sync(), nil
}
