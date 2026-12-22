//go:build linux || windows

package fsmount

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Files-com/files-sdk-go/v3/lib"
)

type fsNode struct {
	path         string
	downloadUri  string
	info         fsNodeInfo
	writeSession *writeSession

	// unmaterialized is true when Create added the node locally but no upload or
	// remote listing has confirmed that the file exists remotely.
	unmaterialized bool

	// pendingVisible keeps a locally-created file visible in directory listings
	// until the remote listing confirms its existence or the upload fails.
	pendingVisible bool

	cacheTTL time.Duration
	logger   lib.LeveledLogger

	// infoExpires is the time when the node info is no longer within the cache
	// window.
	infoExpires time.Time

	// the set of paths that are children of this node.
	childPaths map[string]struct{}

	// childPathsExpires is the time when the child paths need to be rebuilt,
	// or nil when they need it now. updateInfo resets it while other code
	// lists the folder, so it is atomic.
	childPathsExpires atomic.Pointer[time.Time]

	// listed is set once the folder was listed from the storage, so childPaths
	// is its last listing.
	listed atomic.Bool

	// childPathsMutex synchronizes access to childPaths and their rebuilds.
	childPathsMutex sync.Mutex

	// Used to synchronize write-session state on the node.
	writeMu sync.Mutex

	// Used to prevent simultaneous lock/unlock operations.
	lockMutex sync.Mutex

	// Used to prevent changes while calling status type methods like isWriterOpen, isLocked, etc.
	statusMu sync.Mutex
}

var (
	// timeZero is a zero value for time.Time used to indicate that a time has not been set.
	timeZero = time.Time{}
)

type activeUpload struct {
	path         string
	startedAt    time.Time
	cancel       context.CancelFunc
	done         chan struct{}
	doneClosed   bool
	ref          string
	transfer     *transferReporter
	bytesWritten int64
	lastActivity time.Time
	// Guards fields inside activeUpload
	mu sync.Mutex
}

func truncate(s string, length int) string {
	if len(s) <= length {
		return s
	}
	return s[:length] + "..."
}

type fsNodeInfo struct {
	nodeType          nodeType
	size              int64
	creationTime      time.Time
	modTime           time.Time
	lockOwner         string
	remotePermissions string
	uid               uint32
	gid               uint32
}

func (n fsNodeInfo) String() string {
	return fmt.Sprintf("fsNodeInfo{type: %v, size: %d, created: %v, modified: %v, lockOwner: '%s', permissions: '%s', uid: %d, gid: %d}",
		n.nodeType, n.size, n.creationTime, n.modTime, n.lockOwner, n.remotePermissions, n.uid, n.gid)
}

func (n *fsNode) String() string {
	uri := truncate(n.downloadUri, 20) // truncate for readability in logs
	return fmt.Sprintf("fsNode{path: %s, uri: %s, info: %v, expires: %v}", n.path, uri, n.info, n.infoExpires)
}

func (n *fsNode) updateInfo(info fsNodeInfo) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	if n.info.size != info.size || !n.info.modTime.Equal(info.modTime) {
		n.downloadUri = ""
	}
	if info.uid == 0 {
		info.uid = n.info.uid
	}
	if info.gid == 0 {
		info.gid = n.info.gid
	}
	if info.remotePermissions == "" {
		info.remotePermissions = n.info.remotePermissions
	}

	n.info = info
	// Force a rebuild of child paths (if the current node is a directory).
	n.childPathsExpires.Store(nil)
	if info.nodeType == nodeTypeFile {
		n.extendTtl()
	}
}

func (n *fsNode) extendTtl() {
	n.infoExpires = time.Now().Add(n.cacheTTL)
}

func (n *fsNode) updateSize(size int64) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	if n.info.size != size {
		n.downloadUri = ""
	}

	n.info.size = size
	n.extendTtl()
}

func (n *fsNode) updateSizeAtLeast(size int64) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	if size > n.info.size {
		n.downloadUri = ""
		n.info.size = size
	}
	n.extendTtl()
}

func (n *fsNode) setLockOwner(owner string) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.info.lockOwner = owner
	n.extendTtl()
}

func (n *fsNode) setOwner(uid uint32, gid uint32) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.info.uid = uid
	n.info.gid = gid
	n.extendTtl()
}

func (n *fsNode) setRemotePermissions(permissions string) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.info.remotePermissions = normalizeRemotePermissions(permissions)
}

func (n *fsNode) getRemotePermissions() string {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.info.remotePermissions
}

func (n *fsNode) isWritable() bool {
	return strings.Contains(n.getRemotePermissions(), "w")
}

func (n *fsNode) isReadable() bool {
	return strings.Contains(n.getRemotePermissions(), "r")
}

func (n *fsNode) isListable() bool {
	return strings.Contains(n.getRemotePermissions(), "l")
}

func normalizeRemotePermissions(permissions string) string {
	return strings.ToLower(strings.TrimSpace(permissions))
}

func (n fsNodeInfo) hasKnownRemotePermissions() bool {
	return n.remotePermissions != ""
}

func (n fsNodeInfo) isWritable() bool {
	return strings.Contains(n.remotePermissions, "w")
}

func (n fsNodeInfo) isReadable() bool {
	return strings.Contains(n.remotePermissions, "r")
}

func (n fsNodeInfo) isListable() bool {
	return strings.Contains(n.remotePermissions, "l")
}

func (n *fsNode) updateChildPaths(buildChildPaths func(string) (map[string]struct{}, error)) (err error) {
	n.childPathsMutex.Lock()
	defer n.childPathsMutex.Unlock()

	if !n.childPathsExpired() {
		return err
	}

	childPaths, err := buildChildPaths(n.path)
	if err != nil {
		return err
	}

	n.childPaths = childPaths
	n.listed.Store(true)
	expires := time.Now().Add(n.cacheTTL)
	n.childPathsExpires.Store(&expires)
	// infoExpires belongs to statusMu, like the other node info.
	n.statusMu.Lock()
	n.extendTtl()
	n.statusMu.Unlock()
	return err
}

func (n *fsNode) infoExpired() bool {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.infoExpires.IsZero() || n.infoExpires.Before(time.Now())
}

func (n *fsNode) expireInfo() {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.infoExpires = timeZero
	n.downloadUri = ""
}

func (n *fsNode) setPendingVisible() {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.pendingVisible = true
}

func (n *fsNode) clearPendingVisible() {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.pendingVisible = false
}

func (n *fsNode) isPendingVisible() bool {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.pendingVisible
}

func (n *fsNode) markUnmaterialized() {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.unmaterialized = true
}

func (n *fsNode) markMaterialized() {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.unmaterialized = false
}

func (n *fsNode) isUnmaterialized() bool {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.unmaterialized
}

// expireChildPaths makes the next listing of the folder ask the storage.
// expireChildPaths waits for a rebuild in progress, so the next one lists
// the folder again.
func (n *fsNode) expireChildPaths() {
	n.childPathsMutex.Lock()
	defer n.childPathsMutex.Unlock()
	n.childPathsExpires.Store(nil)
}

func (n *fsNode) childPathsExpired() bool {
	expires := n.childPathsExpires.Load()
	return expires == nil || expires.Before(time.Now())
}

// currentInfo returns a copy of the node's info.
func (n *fsNode) currentInfo() fsNodeInfo {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.info
}

func (n *fsNode) isLocked() bool {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.info.lockOwner != ""
}

func (n *fsNode) captureUploadPathAndRef() (string, string) {
	if path, ref, ok := n.captureWriteSessionUploadPathAndRef(); ok {
		return path, ref
	}
	return "", ""
}

func (n *fsNode) hasActiveWriteSession() bool {
	n.writeMu.Lock()
	defer n.writeMu.Unlock()
	return n.writeSession != nil
}

// hasDeferredUpload reports whether the node's save waits for the storage. Its
// working copy is then what the file is, without asking the storage.
func (n *fsNode) hasDeferredUpload() bool {
	session := n.getWriteSession()
	if session == nil {
		return false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.uploadDeferred
}

func (n *fsNode) getWriteSession() *writeSession {
	n.writeMu.Lock()
	defer n.writeMu.Unlock()
	return n.writeSession
}

// beginWriteSessionMutation obtains or creates the session and registers the
// mutation before Rename can inspect it. If a committed-session move is already
// reserved, it waits without holding the node mutex.
func (n *fsNode) beginWriteSessionMutation(initialPath string, workingDir string) (*writeSession, bool, error) {
	for {
		n.writeMu.Lock()
		session := n.writeSession
		created := false
		if session == nil {
			var err error
			session, err = newWriteSession(workingDir, initialPath, n.info.modTime)
			if err != nil {
				n.writeMu.Unlock()
				return nil, false, err
			}

			session.baselineSize = n.info.size
			session.baselineMtime = n.info.modTime
			session.currentSize = n.info.size
			n.writeSession = session
			n.downloadUri = ""
			created = true
		}

		session.mu.Lock()
		if !session.renaming {
			session.mutationCount++
			session.mu.Unlock()
			n.writeMu.Unlock()
			return session, created, nil
		}

		n.writeMu.Unlock()
		for session.renaming {
			session.cond.Wait()
		}
		// Rename updates the session path before waking waiters. Preserve it in
		// case the completed rename also detached this session, then retry under
		// writeMu rather than registering a mutation on a stale session.
		initialPath = session.path
		session.mu.Unlock()
	}
}

// joinWriteSession adds fh to the node's write session, if it has one, under
// the node's lock, so a close can't remove the session while fh joins it.
func (n *fsNode) joinWriteSession(fh uint64) *writeSession {
	n.writeMu.Lock()
	defer n.writeMu.Unlock()
	if n.writeSession != nil {
		n.writeSession.addHandle(fh)
	}
	return n.writeSession
}

// clearWriteSession removes the session and its working copy once the file is
// closed. A save waiting for the storage keeps its session until it is
// uploaded.
func (n *fsNode) clearWriteSession() error {
	return n.removeWriteSession(false, nil)
}

// clearIdleWriteSession clears session like clearWriteSession, unless a handle
// joined it or a change started since it was found idle.
func (n *fsNode) clearIdleWriteSession(session *writeSession) error {
	return n.removeWriteSession(false, session)
}

// discardWriteSession removes the session and its working copy, also a save
// waiting for the storage, as when the file is deleted.
func (n *fsNode) discardWriteSession() error {
	return n.removeWriteSession(true, nil)
}

func (n *fsNode) removeWriteSession(discard bool, idle *writeSession) error {
	n.writeMu.Lock()
	session := n.writeSession
	if session == nil || (idle != nil && session != idle) {
		n.writeMu.Unlock()
		return nil
	}

	session.mu.Lock()
	if idle != nil && (len(session.handles) > 0 || session.mutationCount > 0) {
		session.mu.Unlock()
		n.writeMu.Unlock()
		return nil
	}
	if session.uploadDeferred && !discard {
		session.mu.Unlock()
		n.writeMu.Unlock()
		return nil
	}
	if session.renaming {
		// Release must not wait for a remote move. Keep the session attached so
		// Rename can finish its path transition, then clean it up afterward.
		session.clearAfterRename = true
		session.mu.Unlock()
		n.writeMu.Unlock()
		return nil
	}
	n.writeSession = nil
	session.mu.Unlock()
	n.writeMu.Unlock()
	return session.closeAndRemoveWorkingCopy()
}

func (n *fsNode) finishWriteSessionRename(session *writeSession, path string, succeeded bool) error {
	n.writeMu.Lock()
	session.mu.Lock()
	if succeeded {
		session.path = path
	}
	session.renaming = false

	clearSession := n.writeSession == session && session.clearAfterRename && len(session.handles) == 0
	session.clearAfterRename = false
	if clearSession {
		n.writeSession = nil
	}
	session.cond.Broadcast()
	session.mu.Unlock()
	n.writeMu.Unlock()

	if clearSession {
		return session.closeAndRemoveWorkingCopy()
	}
	return nil
}

func (n *fsNode) readFromWriteSession(buff []byte, ofst int64) (int, bool, error) {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return 0, false, nil
	}

	session.mu.Lock()
	size := session.currentSize
	file := session.workingCopy
	session.mu.Unlock()

	if file == nil {
		return 0, true, io.ErrClosedPipe
	}
	if ofst < 0 {
		ofst = 0
	}
	if ofst >= size {
		return 0, true, nil
	}

	maxRead := min(int64(len(buff)), size-ofst)
	nread, err := file.ReadAt(buff[:maxRead], ofst)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, true, err
	}
	return nread, true, nil
}

func (n *fsNode) writeSessionUploadStats() (string, int64, time.Time, bool) {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return "", 0, timeZero, false
	}

	session.mu.Lock()
	upload := session.upload
	session.mu.Unlock()
	if upload == nil {
		return "", 0, timeZero, true
	}
	ref, bytes, last := upload.stats()
	return ref, bytes, last, true
}

func (n *fsNode) writeSessionCancelUpload() bool {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return false
	}

	session.mu.Lock()
	upload := session.upload
	session.upload = nil
	session.uploading = false
	session.finalizing = false
	session.cond.Broadcast()
	session.mu.Unlock()

	if upload != nil {
		upload.cancelUpload()
	}
	return true
}

func (n *fsNode) writeSessionWaitForFinalize(stallTimeout time.Duration) error {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return nil
	}

	checkInterval := max(stallTimeout/3, time.Second)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	for {
		session.mu.Lock()
		if session.lastUploadErr != nil {
			err := session.lastUploadErr
			session.mu.Unlock()
			return err
		}
		if !session.uploading && !session.finalizing {
			session.mu.Unlock()
			return nil
		}
		upload := session.upload
		session.mu.Unlock()

		if upload == nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}

		select {
		case <-upload.done:
		case <-ticker.C:
			_, _, lastActivity := upload.stats()
			if time.Since(lastActivity) > stallTimeout {
				return context.DeadlineExceeded
			}
		}
	}
}

func (n *fsNode) captureWriteSessionUploadPathAndRef() (string, string, bool) {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return "", "", false
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	session.uploadPathFixed = true
	var ref string
	if session.upload != nil {
		ref, _, _ = session.upload.stats()
	}
	return session.path, ref, true
}

func (n *fsNode) writeSessionCaptureRef(ref string) bool {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return false
	}

	session.mu.Lock()
	upload := session.upload
	session.mu.Unlock()
	if upload == nil {
		return true
	}
	upload.captureRef(ref)
	return true
}

func (n *fsNode) writeSessionStartUpload(cancel context.CancelFunc, transfer *transferReporter) (*activeUpload, bool) {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return nil, false
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	upload := &activeUpload{
		path:         session.path,
		startedAt:    time.Now(),
		cancel:       cancel,
		done:         make(chan struct{}),
		transfer:     transfer,
		lastActivity: time.Now(),
	}
	session.upload = upload
	session.uploading = true
	session.finalizing = true
	session.uploadGeneration = session.generation
	// A save waiting for the storage keeps the destination its deferral set:
	// a file already on the storage is moved there by a rename, not left
	// behind.
	if !session.uploadDeferred {
		session.uploadPathFixed = false
	}
	session.cond.Broadcast()
	return upload, true
}

func (n *fsNode) writeSessionFinishUpload(size int64, err error) bool {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return false
	}

	session.mu.Lock()
	upload := session.upload
	if err == nil {
		// A change made while the file uploaded waits for the next upload.
		if session.generation == session.uploadGeneration {
			session.currentSize = size
			session.dirty = false
		}
		session.remoteCommitted = true
		session.lastUploadErr = nil
		session.uploadDeferred = false
	} else {
		session.lastUploadErr = err
		session.uploadDeferred = false
	}
	session.uploading = false
	session.finalizing = false
	session.upload = nil
	session.cond.Broadcast()
	session.mu.Unlock()

	if upload != nil {
		upload.closeDone()
	}
	return true
}

// writeSessionDeferUpload ends an upload that failed because the storage
// couldn't be reached. The session keeps the saved content, stays writable,
// and waits for a retry. A new file isn't on the storage, so a rename before
// the retry changes where it uploads. A file that is on the storage keeps
// uploading to its path, and a rename moves it on the storage first. transfer
// is the row that shows the save waiting, which the retry goes on with. It
// reports false when the session is gone, as after a delete.
func (n *fsNode) writeSessionDeferUpload(newFile bool, transfer *transferReporter) bool {
	n.writeMu.Lock()
	session := n.writeSession
	if session == nil {
		n.writeMu.Unlock()
		return false
	}

	session.mu.Lock()
	n.writeMu.Unlock()
	upload := session.upload
	session.waitingTransfer = transfer
	session.dirty = true
	session.lastUploadErr = nil
	session.uploadDeferred = true
	session.deferredGeneration = session.uploadGeneration
	session.uploadPathFixed = !newFile
	session.uploading = false
	session.finalizing = false
	session.upload = nil
	session.cond.Broadcast()
	session.mu.Unlock()

	if upload != nil {
		upload.closeDone()
	}
	return true
}

func (n *fsNode) writeSessionRecordProgress(delta int64) *transferReporter {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return nil
	}

	session.mu.Lock()
	upload := session.upload
	session.mu.Unlock()
	if upload != nil {
		upload.recordProgress(delta)
		return upload.transfer
	}
	return nil
}

// writeSessionRecordActivity records that the running upload still moves,
// without counting bytes: its storage client sends what it read earlier, or the
// storage answers while it finishes the upload.
func (n *fsNode) writeSessionRecordActivity() {
	session := n.getWriteSession()
	if session == nil {
		return
	}

	session.mu.Lock()
	upload := session.upload
	session.mu.Unlock()
	if upload != nil {
		upload.recordActivity()
	}
}

// writeSessionAcknowledgeUpload makes the save of the running upload one that
// waits for the storage, so a close that waited for the upload succeeds while
// the upload goes on. The upload then ends like the retry of a waiting save: a
// failure that waits for the storage is retried, and a save the storage
// refuses stays on this computer. It reports whether an upload was running.
func (n *fsNode) writeSessionAcknowledgeUpload() bool {
	session := n.getWriteSession()
	if session == nil {
		return false
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	if session.upload == nil || session.lastUploadErr != nil {
		return false
	}
	session.uploadDeferred = true
	session.deferredGeneration = session.uploadGeneration
	return true
}

func (n *fsNode) poisonedWriteSessionErr() error {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return nil
	}

	session.mu.Lock()
	defer session.mu.Unlock()
	return session.lastUploadErr
}

func (n *fsNode) ensureWriteSessionHydrated(hydrate func(*writeSession) error) error {
	n.writeMu.Lock()
	session := n.writeSession
	n.writeMu.Unlock()
	if session == nil {
		return fmt.Errorf("write session missing for %s", n.path)
	}

	session.mu.Lock()
	if session.lastUploadErr != nil {
		err := session.lastUploadErr
		session.mu.Unlock()
		return err
	}
	if session.hydrated {
		session.mu.Unlock()
		return nil
	}
	session.mu.Unlock()

	if err := hydrate(session); err != nil {
		return err
	}

	session.mu.Lock()
	session.hydrated = true
	session.cond.Broadcast()
	session.mu.Unlock()
	return nil
}

func (n *fsNode) captureRef(ref string) {
	if n.writeSessionCaptureRef(ref) {
		return
	}
}

func (n *fsNode) setDownloadURI(uri string) {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	n.downloadUri = uri
}

func (n *fsNode) getDownloadURI() string {
	n.statusMu.Lock()
	defer n.statusMu.Unlock()
	return n.downloadUri
}

func (n *fsNode) clearDownloadURI() {
	n.setDownloadURI("")
}

// markDeleted clears the remote-file identity from the node so surviving open
// handles behave like a new file rather than a stale reference to a deleted object.
func (n *fsNode) markDeleted() {
	n.updateSize(0)
	n.clearDownloadURI()
	n.expireInfo()
}

func (n *fsNode) uploadActive() bool {
	_, _, _, ok := n.writeSessionUploadStats()
	return ok
}

// waitForUploadWithProgressTimeout blocks until the upload completes or stalls.
// Unlike waitForUploadIfFinalizing, the stall deadline resets whenever upload
// progress is recorded, so a large but actively progressing upload never times
// out prematurely. Returns an error only when no progress has been observed for
// stallTimeout.
func (n *fsNode) waitForUploadWithProgressTimeout(stallTimeout time.Duration) error {
	return n.writeSessionWaitForFinalize(stallTimeout)
}

// runningUploadStats returns the progress of the upload that is sending this
// node's working copy. uploading is false when no upload is running, including
// while a write session is still collecting writes before its first flush.
func (n *fsNode) runningUploadStats() (bytesWritten int64, lastActivity time.Time, uploading bool) {
	session := n.getWriteSession()
	if session == nil {
		return 0, timeZero, false
	}

	session.mu.Lock()
	upload := session.upload
	session.mu.Unlock()
	if upload == nil {
		return 0, timeZero, false
	}
	_, bytesWritten, lastActivity = upload.stats()
	return bytesWritten, lastActivity, true
}

func (n *fsNode) cancelUpload() {
	if n.writeSessionCancelUpload() {
		_ = n.clearWriteSession()
	}
}

func (u *activeUpload) cancelUpload() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cancel != nil {
		u.cancel()
	}
	u.cancel = nil
	u.lastActivity = time.Now()
}

func (u *activeUpload) captureRef(ref string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ref = ref
	u.lastActivity = time.Now()
}

func (u *activeUpload) closeDone() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.doneClosed && u.done != nil {
		close(u.done)
		u.doneClosed = true
	}
}

func (u *activeUpload) recordProgress(delta int64) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bytesWritten += delta
	u.lastActivity = time.Now()
}

func (u *activeUpload) recordActivity() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastActivity = time.Now()
}

func (u *activeUpload) stats() (string, int64, time.Time) {
	u.mu.Lock()
	ref := u.ref
	bytes := u.bytesWritten
	last := u.lastActivity
	u.mu.Unlock()
	return ref, bytes, last
}
