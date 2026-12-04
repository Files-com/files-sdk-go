//go:build windows

package fsmount

import (
	"os"

	"golang.org/x/sys/windows"
)

// replaceDurably renames from over to. With MOVEFILE_WRITE_THROUGH, MoveFileEx
// returns only once the file is moved on the disk. err is the rename's
// failure. syncErr is always nil.
func replaceDurably(from, to string) (syncErr error, err error) {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return nil, err
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return nil, err
	}
	if err := windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return nil, &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil, nil
}
