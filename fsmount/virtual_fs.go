//go:build linux || windows

package fsmount

import (
	"fmt"
	"os"
	path_lib "path"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/cache"
	ff "github.com/Files-com/files-sdk-go/v3/fsmount/internal/flags"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/winfsp/cgofuse/fuse"
)

const (
	officeOwnerFilePrefix = "~$"
	officeOwnerNameLength = 54 // Excel uses 54. Word uses 53, but it accepts 54
)

// nodeType represents the type of a file system node, either a file or a directory.
type nodeType int

const (
	nodeTypeFile nodeType = iota
	nodeTypeDir
)

func (nt nodeType) String() string {
	switch nt {
	case nodeTypeFile:
		return "file"
	case nodeTypeDir:
		return "directory"
	default:
		return "unknown"
	}
}

type fileHandle struct {
	// ID of the file handle, unique within the OpenHandles instance.
	id uint64

	// The node this handle is associated with
	node *fsNode

	// The number of bytes read from the file if opened for reading
	bytesRead atomic.Int64

	// readAt is the time when the file was last read
	readAtMu sync.RWMutex
	readAt   time.Time

	// completeVersion is the file version this handle last found complete in
	// the cache. With sparse reads disabled, completeness is checked once per
	// handle instead of on every cached read.
	completeMu      sync.Mutex
	completeVersion cache.EntryMetadata
	completeKnown   bool

	// The flags used when opening the file
	ff.FuseFlags

	// If the file is stored locally, this is the *os.File represented by this handle
	// If the file is stored remotely, this will be nil.
	localFile *os.File
}

func (fh *fileHandle) String() string {
	return fmt.Sprintf("fileHandle{id: %v, node: %v, flags: %v}", fh.id, fh.node, fh.FuseFlags)
}

// isWriteOp checks if the file handle was opened as a write operation.
func (fh *fileHandle) isWriteOp() bool {
	return !fh.IsReadOnly()
}

// incrementRead increments the number of bytes read from the file
func (fh *fileHandle) incrementRead(n int64) {
	fh.bytesRead.Add(n)
	fh.readAtMu.Lock()
	fh.readAt = time.Now()
	fh.readAtMu.Unlock()
}

func (fh *fileHandle) lastReadAt() time.Time {
	fh.readAtMu.RLock()
	defer fh.readAtMu.RUnlock()
	return fh.readAt
}

func (fh *fileHandle) knownComplete(meta cache.EntryMetadata) bool {
	fh.completeMu.Lock()
	defer fh.completeMu.Unlock()
	return fh.completeKnown && fh.completeVersion.Matches(meta)
}

func (fh *fileHandle) markComplete(meta cache.EntryMetadata) {
	fh.completeMu.Lock()
	defer fh.completeMu.Unlock()
	fh.completeVersion = meta
	fh.completeKnown = true
}

type virtualfs struct {
	cacheTTL time.Duration

	// map from path to fsNode
	nodes map[string]*fsNode

	// map from handle ID to fileHandle
	handles *OpenHandles

	// mutex to protect access to nodes
	nodesMu sync.Mutex

	lib.LeveledLogger

	uid uint32
	gid uint32

	ownerMu sync.Mutex
}

func newVirtualfs(params MountParams, ll lib.LeveledLogger) *virtualfs {
	vfs := &virtualfs{
		nodes:         make(map[string]*fsNode),
		handles:       NewOpenHandles(ll),
		LeveledLogger: ll,
		cacheTTL:      DefaultCacheTTL,
		uid:           ^uint32(0),
		gid:           ^uint32(0),
	}
	if params.CacheTTL > 0 {
		vfs.cacheTTL = params.CacheTTL
	}
	if params.AllowOther {
		// Every user opens the files, so they belong to the user who mounted
		// them rather than to the first user to look at them.
		vfs.uid, vfs.gid = uint32(os.Getuid()), uint32(os.Getgid())
	}
	return vfs
}

func (vfs *virtualfs) ensureContextOwner() {
	vfs.ownerMu.Lock()
	defer vfs.ownerMu.Unlock()

	if vfs.uid != ^uint32(0) && vfs.gid != ^uint32(0) {
		return
	}

	uid, gid, _ := fuse.Getcontext()
	if uid == ^uint32(0) || gid == ^uint32(0) {
		return
	}

	vfs.uid = uid
	vfs.gid = gid
}

func (vfs *virtualfs) destroy() {
	vfs.handles.Close()
}

func (vfs *virtualfs) fetch(path string) (*fsNode, bool) {
	vfs.nodesMu.Lock()
	defer vfs.nodesMu.Unlock()

	node, ok := vfs.nodes[path]
	return node, ok
}

func (vfs *virtualfs) childNodes(dirPath string) map[string]*fsNode {
	vfs.nodesMu.Lock()
	defer vfs.nodesMu.Unlock()

	children := make(map[string]*fsNode)
	for path, node := range vfs.nodes {
		if path != dirPath && path_lib.Dir(path) == dirPath {
			children[path] = node
		}
	}
	return children
}

func (vfs *virtualfs) removeMissingChildren(previous map[string]*fsNode, listed map[string]struct{}) []string {
	openNodes := make(map[*fsNode]bool)
	for _, handle := range vfs.handles.OpenHandles() {
		openNodes[handle.node] = true
	}

	var removed []string
	for path, node := range previous {
		if _, exists := listed[path]; exists || openNodes[node] {
			continue
		}

		// Rename and write-session creation take writeMu before updating the VFS.
		node.writeMu.Lock()
		vfs.nodesMu.Lock()
		node.statusMu.Lock()
		if vfs.nodes[path] == node && node.writeSession == nil && !node.unmaterialized && !node.pendingVisible {
			delete(vfs.nodes, path)
			removed = append(removed, path)
		}
		node.statusMu.Unlock()
		vfs.nodesMu.Unlock()
		node.writeMu.Unlock()
	}
	return removed
}

func (vfs *virtualfs) getOrCreate(path string, nt nodeType) (node *fsNode) {
	vfs.nodesMu.Lock()
	defer vfs.nodesMu.Unlock()

	node, ok := vfs.nodes[path]
	if !ok {
		node = &fsNode{
			path:     path,
			cacheTTL: vfs.cacheTTL,
			logger:   vfs.LeveledLogger,
		}
		node.updateInfo(fsNodeInfo{
			nodeType:     nt,
			creationTime: time.Now(),
			modTime:      time.Now(),
		})
		if nt == nodeTypeDir {
			node.childPaths = make(map[string]struct{})
		}

		vfs.add(node)
	}

	return node
}

func (vfs *virtualfs) rename(oldPath string, newPath string) *fsNode {
	node, ok := vfs.fetch(oldPath)
	if !ok {
		return nil
	}

	vfs.remove(oldPath)
	node.path = newPath

	vfs.nodesMu.Lock()
	vfs.add(node)
	vfs.nodesMu.Unlock()

	return node
}

func (vfs *virtualfs) add(node *fsNode) {
	vfs.nodes[node.path] = node

	parentPath := path_lib.Dir(node.path)
	if parentPath != node.path {
		if parent, ok := vfs.nodes[parentPath]; ok {
			parent.childPaths[node.path] = struct{}{}
		}
	}
}

func (vfs *virtualfs) remove(path string) {
	vfs.nodesMu.Lock()
	defer vfs.nodesMu.Unlock()

	delete(vfs.nodes, path)

	parentPath := path_lib.Dir(path)
	if parentPath != path {
		if parent, ok := vfs.nodes[parentPath]; ok {
			delete(parent.childPaths, path)
		}
	}
}

func (vfs *virtualfs) expireNodeInfo(path string) {
	node := vfs.getOrCreate(path, nodeTypeDir)
	node.expireInfo()
	parentPath := path_lib.Dir(path)
	parent := vfs.getOrCreate(parentPath, nodeTypeDir)
	parent.expireInfo()
}

func (vfs *virtualfs) fetchLockTarget(path string) (*fsNode, bool) {
	if !isMsOfficeOwnerFile(path) {
		return nil, false
	}

	lockSuffix := path_lib.Base(path)[len(officeOwnerFilePrefix):]

	if parent, ok := vfs.fetch(path_lib.Dir(path)); ok {
		for childPath := range parent.childPaths {
			if strings.HasSuffix(childPath, lockSuffix) && !isMsOfficeOwnerFile(childPath) {
				return vfs.fetch(childPath)
			}
		}
	}

	return nil, false
}

// writeSessionNodes returns the nodes that have a write session.
func (vfs *virtualfs) writeSessionNodes() []*fsNode {
	vfs.nodesMu.Lock()
	nodes := make([]*fsNode, 0, len(vfs.nodes))
	for _, node := range vfs.nodes {
		nodes = append(nodes, node)
	}
	vfs.nodesMu.Unlock()

	var withSession []*fsNode
	for _, node := range nodes {
		if node.getWriteSession() != nil {
			withSession = append(withSession, node)
		}
	}
	return withSession
}

// deferredUploadNodes returns the nodes whose save waits for the storage.
func (vfs *virtualfs) deferredUploadNodes() []*fsNode {
	var deferred []*fsNode
	for _, node := range vfs.writeSessionNodes() {
		if session := node.getWriteSession(); session != nil {
			session.mu.Lock()
			if session.uploadDeferred {
				deferred = append(deferred, node)
			}
			session.mu.Unlock()
		}
	}
	return deferred
}

func (vfs *virtualfs) locallyVisibleChildPaths(dirPath string) map[string]struct{} {
	vfs.nodesMu.Lock()
	defer vfs.nodesMu.Unlock()

	pending := make(map[string]struct{})
	dirNode, ok := vfs.nodes[dirPath]
	if !ok || dirNode.info.nodeType != nodeTypeDir {
		return pending
	}
	// Collect direct children that must remain visible locally. Unmaterialized
	// placeholders have no remote counterpart, while pending-visible files are
	// waiting for a completed upload to appear in the remote listing.
	for nodePath, node := range vfs.nodes {
		if nodePath != dirPath && path_lib.Dir(nodePath) == dirPath && (node.isPendingVisible() || node.isUnmaterialized()) {
			pending[nodePath] = struct{}{}
		}
	}
	return pending
}

func isMsOfficeOwnerFile(path string) bool {
	filename := path_lib.Base(path)
	return strings.HasPrefix(filename, officeOwnerFilePrefix)
}

func buildOwnerFile(node *fsNode) []byte {
	owner := node.info.lockOwner
	length := officeOwnerNameLength

	// Truncate the owner name if it's too long.
	if len(owner) > length {
		owner = owner[:length]
	}

	// Prefix the owner name with a byte indicating its length. Do this _after_ truncating the name.
	owner = fmt.Sprintf("%c%s", byte(len(owner)), owner)
	length++

	// Create a buffer and write the owner name in both single-byte and double-byte formats.
	ownerBuffer := make([]byte, length*3)
	for i, b := range []byte(owner) {
		ownerBuffer[i] = b
		ownerBuffer[length+(i*2)] = b
	}
	return ownerBuffer
}

func logPanics(log lib.LeveledLogger) {
	if r := recover(); r != nil {
		log.Error("Panic: %v\nStack trace:\n%s", r, debug.Stack())
		panic(r)
	}
}
