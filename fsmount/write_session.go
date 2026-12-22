//go:build linux || windows

package fsmount

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Files-com/files-sdk-go/v3/lib/privatefile"
)

type writeSession struct {
	path            string
	workingCopyPath string
	workingCopy     *os.File
	ownedDir        string
	baselineSize    int64
	// baselineMtime is the storage's modification time of the file when the
	// session started, with baselineSize the version it was.
	baselineMtime    time.Time
	currentSize      int64
	mtime            time.Time
	mtimeExplicit    bool
	hydrated         bool
	dirty            bool
	uploading        bool
	finalizing       bool
	remoteCommitted  bool
	uploadPathFixed  bool
	renaming         bool
	mutationCount    int
	clearAfterRename bool
	lastUploadErr    error
	// uploadDeferred is set when the last upload failed because the storage
	// couldn't be reached. The session then keeps the saved content until a
	// retry uploads it.
	uploadDeferred bool
	// recordedPath is the working copy whose save has a record, waiting for
	// upload. While the file is edited again the edit goes to a new working
	// copy, and savedCopy keeps the recorded one intact until the edit is saved.
	recordedPath  string
	savedCopyPath string
	savedCopy     *os.File
	// generation counts the changes to the working copy. uploadGeneration is
	// the one the last upload started from, and deferredGeneration the one
	// that waits for the storage.
	generation         uint64
	uploadGeneration   uint64
	deferredGeneration uint64
	// retryHeld holds off retries while the storage deletes or replaces the
	// file.
	retryHeld bool
	// retrying is set while a retry uploads the save in the background.
	retrying bool
	// uploadStarted is set once a save of the file started uploading to storage
	// that may keep part of it, until one is uploaded.
	uploadStarted bool
	// waitingTransfer is the row that shows the save waiting for the storage.
	// The retry reports on it, so the save keeps one row until it uploads.
	waitingTransfer *transferReporter

	handles map[uint64]struct{}
	upload  *activeUpload

	mu   sync.Mutex
	cond *sync.Cond
}

// newWriteSession creates the working copy of the file at path inside workingDir, a
// directory only the current user can read (the mount's private storage). The working copy
// holds the file's content while it is written and uploaded, so it must never be readable
// by other users. When workingDir is empty, as it is for a RemoteFs built without a mount,
// a private directory is created for this session and removed with the working copy.
func newWriteSession(workingDir string, path string, mtime time.Time) (*writeSession, error) {
	var ownedDir string
	if workingDir == "" {
		if err := privatefile.CheckContainer(os.TempDir()); err != nil {
			return nil, fmt.Errorf("temporary directory cannot hold a private working copy: %w", err)
		}
		dir, err := privatefile.MkdirTemp("", "filescomfs-write-*")
		if err != nil {
			return nil, err
		}
		workingDir, ownedDir = dir, dir
	}
	f, err := createWorkingCopy(workingDir)
	if err != nil {
		if ownedDir != "" {
			_ = os.Remove(ownedDir)
		}
		return nil, err
	}

	session := &writeSession{
		path:            path,
		workingCopyPath: f.Name(),
		workingCopy:     f,
		ownedDir:        ownedDir,
		mtime:           mtime,
		handles:         make(map[uint64]struct{}),
	}
	session.cond = sync.NewCond(&session.mu)
	return session, nil
}

// createWorkingCopy creates a working copy in dir. Everything that opens it
// uses openLocalFile, so it can be deleted while it is open on Windows too:
// its upload may still read it when the file is deleted or the mount stops.
func createWorkingCopy(dir string) (*os.File, error) {
	created, err := os.CreateTemp(dir, "filescomfs-write-*")
	if err != nil {
		return nil, err
	}
	created.Close()
	f, err := openLocalFile(created.Name(), os.O_RDWR, 0)
	if err != nil {
		_ = os.Remove(created.Name())
		return nil, err
	}
	return f, nil
}

// restoreWriteSession reopens the working copy of a save that hadn't been
// uploaded when the mount last stopped, so it is uploaded once the storage can
// be reached. The upload of a file that is on the storage goes to its path, so
// a rename moves the file on the storage first.
func restoreWriteSession(path string, workingCopyPath string, mtime time.Time, newFile bool) (*writeSession, error) {
	f, err := openLocalFile(workingCopyPath, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	session := &writeSession{
		path:            path,
		workingCopyPath: workingCopyPath,
		workingCopy:     f,
		baselineSize:    info.Size(),
		currentSize:     info.Size(),
		mtime:           mtime,
		hydrated:        true,
		dirty:           true,
		uploadDeferred:  true,
		recordedPath:    workingCopyPath,
		uploadPathFixed: !newFile,
		handles:         make(map[uint64]struct{}),
	}
	session.cond = sync.NewCond(&session.mu)
	return session, nil
}

// takeWaitingTransfer returns the row of the save waiting for the storage, if
// there is one, for the upload that tries it again.
func (s *writeSession) takeWaitingTransfer() *transferReporter {
	s.mu.Lock()
	defer s.mu.Unlock()
	transfer := s.waitingTransfer
	s.waitingTransfer = nil
	return transfer
}

func (s *writeSession) closeAndRemoveWorkingCopy() error {
	if transfer := s.takeWaitingTransfer(); transfer != nil {
		transfer.Canceled()
	}
	s.mu.Lock()
	path := s.workingCopyPath
	f := s.workingCopy
	s.workingCopy = nil
	savedPath, saved := s.savedCopyPath, s.savedCopy
	s.savedCopyPath, s.savedCopy = "", nil
	s.mu.Unlock()

	var errs []error
	if saved != nil {
		errs = append(errs, saved.Close(), os.Remove(savedPath))
		if err := os.Remove(pendingRecordPath(savedPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if f != nil {
		errs = append(errs, f.Close())
	}
	if path != "" {
		errs = append(errs, os.Remove(path))
		// The record of a save waiting for upload, when there is one.
		if err := os.Remove(pendingRecordPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if s.ownedDir != "" {
		errs = append(errs, os.Remove(s.ownedDir))
	}

	return errors.Join(errs...)
}

// waitForRetry waits for a retry that is uploading the save in the
// background, so a new change isn't marked uploaded when it finishes.
func (s *writeSession) waitForRetry() {
	s.mu.Lock()
	for s.retrying {
		s.cond.Wait()
	}
	s.mu.Unlock()
}

func (s *writeSession) addHandle(fh uint64) {
	if fh == ^uint64(0) {
		return
	}
	s.mu.Lock()
	s.handles[fh] = struct{}{}
	s.mu.Unlock()
}

func (s *writeSession) removeHandle(fh uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.handles, fh)
	return len(s.handles)
}

func (s *writeSession) hasHandle(fh uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.handles[fh]
	return ok
}

func (s *writeSession) endMutation() {
	s.mu.Lock()
	s.mutationCount--
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *writeSession) snapshot() writeSessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeSessionSnapshot{
		path:          s.path,
		currentSize:   s.currentSize,
		mtime:         s.mtime,
		hydrated:      s.hydrated,
		dirty:         s.dirty,
		uploading:     s.uploading,
		finalizing:    s.finalizing,
		lastUploadErr: s.lastUploadErr,
		handleCount:   len(s.handles),
	}
}

type writeSessionSnapshot struct {
	path          string
	currentSize   int64
	mtime         time.Time
	hydrated      bool
	dirty         bool
	uploading     bool
	finalizing    bool
	lastUploadErr error
	handleCount   int
}
