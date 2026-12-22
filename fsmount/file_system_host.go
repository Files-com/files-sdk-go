//go:build windows || (linux && !fuse3)

package fsmount

import "github.com/winfsp/cgofuse/fuse"

type fileSystemHost = fuse.FileSystemHost

func newFileSystemHost(fs *Filescomfs, _ MountParams) *fileSystemHost {
	return fuse.NewFileSystemHost(fs)
}
