package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// pendingEntry holds a queued PROPPATCH with an expiry time.
type pendingEntry struct {
	props   map[string]string
	expires time.Time
	isDir   bool // directories exist synchronously in OneDrive — fire immediately
}

// OverlayData holds shared state for the overlay filesystem.
type OverlayData struct {
	client      *Client
	name        string // mount name, used in debug log prefix
	mountPoint  string // overlay mount point, for symlink target rewriting
	backingPath string // rclone VFS backing mount path (for startup dir-cache warming)
	defUID      uint32
	defGID      uint32
	ownership   string // "mount_user" or "preserve"
	debug       bool   // enable per-op debug logging (set via log_level: debug in config)

	pendingMu sync.Mutex
	pending   map[string]pendingEntry // davPath → PROPPATCH entry
	flushCh   chan struct{}           // non-blocking signal to wake flush goroutine

	deleteMu    sync.Mutex
	deleteQueue map[string]string // davPath → backingPath (files queued for async delete)
	deleteCh    chan struct{}     // non-blocking signal to wake delete worker

	// deleted tracks paths removed via fast Graph API delete.
	// rclone's VFS cache may still show these paths for up to --dir-cache-time;
	// this set masks them so posixfs immediately returns ENOENT.
	// Entries are removed when a new file/dir is created at the same path.
	deletedMu sync.RWMutex
	deleted   map[string]struct{}

	// forgetDir calls rclone RC vfs/forget to lazily evict a directory and
	// its descendants from rclone's VFS dir cache (re-read deferred to next
	// access).  Used for delete invalidation where immediate consistency is
	// not required.  Set by mount.go.
	forgetDir func(absPath string) error

	// refreshDir calls rclone RC vfs/refresh to SYNCHRONOUSLY re-read a
	// directory from OneDrive, updating rclone's in-memory item ID cache.
	// Used after Graph API CreateFolder so rclone has the correct item ID
	// before the verify ReadDir step.  Set by mount.go.
	refreshDir func(absPath string) error
}

// pendingTTL is how long a queued PROPPATCH is retried before being abandoned.
// Covers the case where a file is written to the rclone VFS cache but never
// successfully uploaded to OneDrive (e.g. root-level write denied).
const pendingTTL = time.Hour

// StartFlushWorker replaces the old per-write goroutine + watchdog combo.
//
// Design:
//   - A single goroutine owns all PROPPATCH retries (no per-write goroutines).
//   - Wakes on flushCh signal (new item added) or after maxFlushInterval fallback.
//   - Batches up to batchSize ready-to-fire items per Graph API $batch call,
//     reducing N individual PATCHes to ceil(N/batchSize) calls for bulk ops.
//   - Items whose OneDrive file hasn't appeared yet (404) are kept pending and
//     retried on the next flush cycle with exponential back-off.
//   - Items not flushed after pendingTTL are abandoned (file never uploaded).
//
// Called once per mount from mount.go.
func (o *OverlayData) StartFlushWorker(ctx context.Context) {
	const (
		batchSize        = 20 // Graph API $batch limit
		maxFlushInterval = 30 * time.Second
		initialDelay     = 200 * time.Millisecond // min wait after first write before firing
	)
	go func() {
		timer := time.NewTimer(maxFlushInterval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-o.flushCh:
				// New item added — wait a short moment to coalesce rapid writes
				// (e.g. chmod -R fires dozens of writes in quick succession).
				time.Sleep(initialDelay)
			case <-timer.C:
			}

			backoff := o.flushOnce(batchSize)
			nextInterval := maxFlushInterval
			if backoff > 0 {
				log.Printf("[posixfs] metadata flush rate limited, pausing %s", backoff)
				nextInterval = backoff
			}

			// Reset timer.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(nextInterval)
		}
	}()
}

// flushOnce processes all pending PROPPATCHes in batches of batchSize.
// Returns a non-zero duration if OneDrive rate-limited us (caller should pause).
// Items that succeed or get 404 (file deleted) are removed. 400 invalidRequest
// (EAGAIN — file still in rclone write-back buffer) is retried next cycle.
// Items past pendingTTL are abandoned.
func (o *OverlayData) flushOnce(batchSize int) time.Duration {
	now := time.Now()

	// Snapshot pending, expiring stale entries.
	o.pendingMu.Lock()
	ready := make([]string, 0, len(o.pending))
	for p, e := range o.pending {
		if now.After(e.expires) {
			log.Printf("[posixfs] abandoning stale PROPPATCH for %q (pending >%s)", p, pendingTTL)
			o.client.cacheInvalidate(p)
			delete(o.pending, p)
			continue
		}
		ready = append(ready, p)
	}
	o.pendingMu.Unlock()

	if len(ready) == 0 {
		return 0
	}

	// Process in batches of batchSize.
	for start := 0; start < len(ready); start += batchSize {
		end := start + batchSize
		if end > len(ready) {
			end = len(ready)
		}
		batch := ready[start:end]
		results, retryAfter := o.client.BatchProppatch(batch)
		if retryAfter > 0 {
			// Entire batch was rate-limited — stop processing and signal caller.
			return retryAfter
		}
		for _, r := range results {
			if r.Err == nil || r.Err == syscall.ENOENT {
				// Success or file not found on OneDrive (deleted or never uploaded).
				// Either way discard — storing metadata for a nonexistent file is pointless.
				o.client.cacheClearDirty(r.DavPath)
				o.pendingMu.Lock()
				delete(o.pending, r.DavPath)
				o.pendingMu.Unlock()
			} else {
				log.Printf("[posixfs] PROPPATCH retry: %q error: %v", r.DavPath, r.Err)
			}
		}
	}

	o.pendingMu.Lock()
	remaining := len(o.pending)
	o.pendingMu.Unlock()
	if remaining > 0 {
		log.Printf("[posixfs] metadata flush: %d/%d synced, %d pending retry",
			len(ready)-remaining, len(ready), remaining)
	}
	return 0
}

// StartDeleteWorker processes queued async file deletions in batches.
//
// When Unlink is called, posixfs returns success immediately and enqueues the
// actual deletion here. The worker batches up to 20 deletes per Graph API
// $batch call, reducing N sequential round-trips to ceil(N/20) parallel calls.
// Files not yet on OneDrive (404) are retried via rclone os.Remove as fallback.
//
// Called once per mount from mount.go.
func (o *OverlayData) StartDeleteWorker(ctx context.Context) {
	const (
		batchSize    = 20
		initialDelay = 100 * time.Millisecond // coalesce rapid deletes
		maxInterval  = 10 * time.Second
	)
	go func() {
		timer := time.NewTimer(maxInterval)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-o.deleteCh:
				time.Sleep(initialDelay)
			case <-timer.C:
			}

			o.flushDeletes(batchSize)

			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(maxInterval)
		}
	}()
}

// flushDeletes processes the delete queue in batches via Graph API $batch DELETE.
func (o *OverlayData) flushDeletes(batchSize int) {
	o.deleteMu.Lock()
	if len(o.deleteQueue) == 0 {
		o.deleteMu.Unlock()
		return
	}
	// Snapshot the queue.
	snapshot := make(map[string]string, len(o.deleteQueue))
	for dp, bp := range o.deleteQueue {
		snapshot[dp] = bp
	}
	o.deleteMu.Unlock()

	davPaths := make([]string, 0, len(snapshot))
	for dp := range snapshot {
		davPaths = append(davPaths, dp)
	}

	for start := 0; start < len(davPaths); start += batchSize {
		end := start + batchSize
		if end > len(davPaths) {
			end = len(davPaths)
		}
		batch := davPaths[start:end]
		errs := o.client.BatchDelete(batch)
		for i, dp := range batch {
			if errs[i] == nil {
				// Graph API delete succeeded (or 404 = already gone).
				o.deleteMu.Lock()
				delete(o.deleteQueue, dp)
				o.deleteMu.Unlock()
				// Best-effort rclone VFS cleanup — skip if already removed.
				bp := snapshot[dp]
				go func(bp string) {
					if err := os.Remove(bp); err != nil && !os.IsNotExist(err) {
						// Ignore I/O errors — parent dir likely already purged by Rmdir.
					}
				}(bp)
				// Evict from rclone VFS cache so it doesn't serve stale entries.
				if o.forgetDir != nil {
					go func(bp string) {
						_ = o.forgetDir(bp)
					}(bp)
				}
			} else {
				// Graph API failed — file may not be on OneDrive yet (still in rclone VFS).
				// Fall back to rclone os.Remove directly.
				if err := os.Remove(snapshot[dp]); err == nil || os.IsNotExist(err) {
					o.deleteMu.Lock()
					delete(o.deleteQueue, dp)
					o.deleteMu.Unlock()
				}
				// else: leave in queue for next cycle
			}
		}
	}

	o.deleteMu.Lock()
	remaining := len(o.deleteQueue)
	o.deleteMu.Unlock()
	if remaining > 0 {
		log.Printf("[posixfs/%s] delete worker: %d/%d done, %d pending retry",
			o.name, len(snapshot)-remaining, len(snapshot), remaining)
	}
}

// StartDeltaSync runs a background goroutine that:
//  1. Immediately warms the entire metadata cache via a Graph API delta query
//     (one or a few API calls for the whole drive, vs per-directory on demand).
//  2. Polls for incremental changes every interval using the saved delta token.
//
// This eliminates most Graph API calls during normal filesystem traversal —
// Lookup, Getattr, and Readdir all become cache hits after the initial warm.
func (o *OverlayData) StartDeltaSync(ctx context.Context, interval time.Duration) {
	defMeta := Meta{UID: o.defUID, GID: o.defGID}
	go func() {
		if err := o.client.WarmCache(ctx, defMeta); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[posixfs] delta warm cache error: %v — will retry on next poll", err)
		}
		// After metadata cache is warm, pre-read all directories from the
		// rclone backing mount so its VFS dir cache is also populated.
		// Without this, the first ls -lR after restart is slow (~500ms per dir
		// as rclone fetches each from OneDrive on demand).
		if o.backingPath != "" {
			o.warmBackingDirs(ctx)
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := o.client.PollDelta(ctx, defMeta); err != nil {
					if ctx.Err() != nil {
						return
					}
					log.Printf("[posixfs] delta poll error: %v", err)
				}
			}
		}
	}()
}

// warmBackingDirs reads every known directory from the rclone backing mount to
// populate rclone's VFS dir cache. Called once after WarmCache so the first
// ls -lR doesn't hit OneDrive for each directory.
func (o *OverlayData) warmBackingDirs(ctx context.Context) {
	dirs := o.client.dirCacheKeys()
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, dp := range dirs {
		if ctx.Err() != nil {
			break
		}
		var backingDir string
		if dp == "" {
			backingDir = o.backingPath
		} else {
			backingDir = filepath.Join(o.backingPath, dp)
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(p string) {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			os.ReadDir(p) //nolint:errcheck — best-effort backing warm
		}(backingDir)
	}
	wg.Wait()
	log.Printf("[posixfs] backing warm complete: %d dirs pre-read", len(dirs))
}

// OverlayNode extends LoopbackNode with WebDAV metadata support.
// All file I/O passes through to the backing FS (rclone mount).
// Only metadata operations (chmod, chown, symlinks) are intercepted.
type OverlayNode struct {
	fs.LoopbackNode
	overlay *OverlayData
}

// Compile-time interface checks for overridden methods.
var (
	_ fs.NodeLookuper   = (*OverlayNode)(nil)
	_ fs.NodeGetattrer  = (*OverlayNode)(nil)
	_ fs.NodeSetattrer  = (*OverlayNode)(nil)
	_ fs.NodeReaddirer  = (*OverlayNode)(nil)
	_ fs.NodeCreater    = (*OverlayNode)(nil)
	_ fs.NodeMkdirer    = (*OverlayNode)(nil)
	_ fs.NodeUnlinker   = (*OverlayNode)(nil)
	_ fs.NodeRmdirer    = (*OverlayNode)(nil)
	_ fs.NodeRenamer    = (*OverlayNode)(nil)
	_ fs.NodeSymlinker  = (*OverlayNode)(nil)
	_ fs.NodeReadlinker = (*OverlayNode)(nil)
)

// ── helpers ──────────────────────────────────────────────────────────────────

// backingPath returns the full path on the backing filesystem.
func (n *OverlayNode) backingPath() string {
	return filepath.Join(n.RootData.Path, n.Path(n.Root()))
}

// davPath returns the WebDAV-relative path for this node.
func (n *OverlayNode) davPath() string {
	return n.Path(n.Root())
}

// childDavPath returns the WebDAV-relative path for a child.
func (n *OverlayNode) childDavPath(name string) string {
	dp := n.davPath()
	if dp == "" {
		return name
	}
	return dp + "/" + name
}

func (n *OverlayNode) defMeta() Meta {
	return Meta{UID: n.overlay.defUID, GID: n.overlay.defGID, Mode: 0}
}

// buildProppatchProps returns the props map for an async PROPPATCH on a newly
// created file or directory. Returns nil if nothing needs storing:
//   - In mount_user mode uid/gid are always overridden at read time, so they
//     are never included — storing them wastes Graph API quota.
//   - Files with mode 0644 and dirs with mode 0755 match rclone VFS defaults,
//     so those modes don't need persisting either.
func (n *OverlayNode) buildProppatchProps(mode uint32, isDir bool) map[string]string {
	props := map[string]string{}
	if n.overlay.ownership != "mount_user" {
		props["uid"] = fmt.Sprintf("%d", n.overlay.defUID)
		props["gid"] = fmt.Sprintf("%d", n.overlay.defGID)
	}
	defaultMode := uint32(0644)
	if isDir {
		defaultMode = 0755
	}
	if (mode & 0777) != defaultMode {
		props["mode"] = fmt.Sprintf("%o", mode&0777)
	}
	if len(props) == 0 {
		return nil
	}
	return props
}

// debugf logs a FUSE op trace line when debug mode is enabled.
func (n *OverlayNode) debugf(format string, args ...interface{}) {
	if n.overlay.debug {
		log.Printf("[posixfs/"+n.overlay.name+"] "+format, args...)
	}
}

// isDeleted reports whether davPath (or any of its ancestors) was fast-deleted
// via Graph API and is still stale in rclone's VFS cache.
func (n *OverlayNode) isDeleted(davPath string) bool {
	n.overlay.deletedMu.RLock()
	defer n.overlay.deletedMu.RUnlock()
	for dp := range n.overlay.deleted {
		if davPath == dp || strings.HasPrefix(davPath, dp+"/") {
			return true
		}
	}
	return false
}

// markDeleted adds davPath to the deleted set.
func (n *OverlayNode) markDeleted(davPath string) {
	n.overlay.deletedMu.Lock()
	n.overlay.deleted[davPath] = struct{}{}
	n.overlay.deletedMu.Unlock()
}

// unmarkDeleted removes davPath from the deleted set (called on create/mkdir).
func (n *OverlayNode) unmarkDeleted(davPath string) {
	n.overlay.deletedMu.Lock()
	for dp := range n.overlay.deleted {
		if dp == davPath || strings.HasPrefix(dp, davPath+"/") {
			delete(n.overlay.deleted, dp)
		}
	}
	n.overlay.deletedMu.Unlock()
}

// stableAttr computes StableAttr from a stat, matching LoopbackRoot.idFromStat logic.
func (n *OverlayNode) stableAttr(st *syscall.Stat_t) fs.StableAttr {
	swapped := (uint64(st.Dev) << 32) | (uint64(st.Dev) >> 32)
	swappedRootDev := (n.RootData.Dev << 32) | (n.RootData.Dev >> 32)
	return fs.StableAttr{
		Mode: uint32(st.Mode),
		Gen:  1,
		Ino:  (swapped ^ swappedRootDev) ^ st.Ino,
	}
}

// getMeta retrieves POSIX metadata from cache or network.
func (n *OverlayNode) getMeta(davPath string) Meta {
	item, ok := n.overlay.client.cacheGet(davPath)
	if ok && item.MetaKnown {
		return item.Meta
	}
	// Cache miss or incomplete delta-warmed metadata: fetch directly from the
	// item endpoint, which reliably returns description for mode/symlink state.
	items, err := n.overlay.client.propfindSingle(davPath, n.defMeta())
	if err != nil || len(items) == 0 {
		if ok {
			return item.Meta
		}
		return n.defMeta()
	}
	return items[0].Meta
}

// mergeAttr overlays WebDAV metadata (uid, gid, mode, symlink) onto a stat-based Attr.
func (n *OverlayNode) mergeAttr(out *fuse.Attr, meta Meta) {
	// UID/GID
	// mount_user: always report defUID/defGID — ignores stored values.
	// This is required when mounting into LXC containers with a uid idmap offset
	// (e.g. Hostid=1000000): set defUID = idmap_base + desired_container_uid.
	// preserve: use stored UID/GID from OneDrive description, fall back to defUID/defGID.
	if n.overlay.ownership == "mount_user" {
		out.Uid = n.overlay.defUID
		out.Gid = n.overlay.defGID
	} else {
		if meta.UID != 0 && meta.UID != 65534 {
			out.Uid = meta.UID
		} else {
			out.Uid = n.overlay.defUID
		}
		if meta.GID != 0 && meta.GID != 65534 {
			out.Gid = meta.GID
		} else {
			out.Gid = n.overlay.defGID
		}
	}
	// Permission bits — apply when explicitly stored (HasMode) OR non-zero.
	// HasMode distinguishes "chmod 000 was applied" from "no mode stored yet".
	if meta.HasMode || meta.Mode != 0 {
		out.Mode = (out.Mode & syscall.S_IFMT) | meta.Mode
	}
	// Symlink override: change S_IFREG → S_IFLNK
	if meta.Type == "symlink" {
		perm := meta.Mode
		if perm == 0 {
			perm = 0777
		}
		out.Mode = syscall.S_IFLNK | perm
		out.Size = uint64(len(meta.Target))
	}
}

// asyncProppatch enqueues a PROPPATCH for the flush worker.
// For directories (isDir=true) the flush worker fires on its next wake (≤200ms);
// for files it also fires quickly but retries on 404 until the file is uploaded.
// Preserves the original expiry on re-queue so rapid successive ops don't reset
// the pendingTTL clock.
func (n *OverlayNode) asyncProppatch(davPath string, props map[string]string, isDir bool) {
	n.overlay.pendingMu.Lock()
	if existing, ok := n.overlay.pending[davPath]; ok {
		n.overlay.pending[davPath] = pendingEntry{props: props, expires: existing.expires, isDir: isDir}
	} else {
		n.overlay.pending[davPath] = pendingEntry{props: props, expires: time.Now().Add(pendingTTL), isDir: isDir}
	}
	n.overlay.pendingMu.Unlock()

	// Signal the flush worker (non-blocking — worker may already be awake).
	select {
	case n.overlay.flushCh <- struct{}{}:
	default:
	}
}

// ── Lookup ───────────────────────────────────────────────────────────────────

func (n *OverlayNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	childDP := n.childDavPath(name)
	n.debugf("Lookup parent=%q name=%q", n.davPath(), name)
	if n.isDeleted(childDP) {
		n.debugf("Lookup parent=%q name=%q → ENOENT (deleted)", n.davPath(), name)
		return nil, syscall.ENOENT
	}

	p := filepath.Join(n.backingPath(), name)
	st := syscall.Stat_t{}
	if err := syscall.Lstat(p, &st); err != nil {
		n.debugf("Lookup parent=%q name=%q → %v", n.davPath(), name, err)
		return nil, fs.ToErrno(err)
	}

	meta := n.getMeta(childDP)

	out.Attr.FromStat(&st)
	n.mergeAttr(&out.Attr, meta)

	// If metadata says symlink, override stat mode for correct inode type.
	if meta.Type == "symlink" {
		st.Mode = (st.Mode &^ syscall.S_IFMT) | syscall.S_IFLNK
	}

	node := n.RootData.NewNode(n.RootData, n.EmbeddedInode(), name, &st)
	ch := n.NewInode(ctx, node, n.stableAttr(&st))
	n.debugf("Lookup parent=%q name=%q → ok mode=%04o", n.davPath(), name, out.Attr.Mode&0777)
	return ch, 0
}

// ── Getattr ──────────────────────────────────────────────────────────────────

func (n *OverlayNode) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	n.debugf("Getattr path=%q", n.davPath())
	if f != nil {
		if fga, ok := f.(fs.FileGetattrer); ok {
			if errno := fga.Getattr(ctx, out); errno != 0 {
				return errno
			}
			meta := n.getMeta(n.davPath())
			n.mergeAttr(&out.Attr, meta)
			return 0
		}
	}

	p := n.backingPath()
	st := syscall.Stat_t{}
	var err error
	if &n.Inode == n.Root() {
		err = syscall.Stat(p, &st)
	} else {
		err = syscall.Lstat(p, &st)
	}
	if err != nil {
		n.debugf("Getattr path=%q → %v", n.davPath(), err)
		return fs.ToErrno(err)
	}

	out.FromStat(&st)
	meta := n.getMeta(n.davPath())
	n.mergeAttr(&out.Attr, meta)
	return 0
}

// ── Setattr ──────────────────────────────────────────────────────────────────

func (n *OverlayNode) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	n.debugf("Setattr path=%q valid=0x%x", n.davPath(), in.Valid)
	p := n.backingPath()

	// Fail fast if backing FS (rclone) is not accessible.
	if _, err := os.Lstat(p); err != nil {
		return fs.ToErrno(err)
	}

	dp := n.davPath()
	props := map[string]string{}

	// Mode/uid/gid → PROPPATCH (rclone doesn't support these)
	if m, ok := in.GetMode(); ok {
		props["mode"] = fmt.Sprintf("%o", m&0777)
	}
	if uid, ok := in.GetUID(); ok {
		props["uid"] = fmt.Sprintf("%d", uid)
	}
	if gid, ok := in.GetGID(); ok {
		props["gid"] = fmt.Sprintf("%d", gid)
	}

	// Size → backing FS (rclone handles truncate)
	if sz, ok := in.GetSize(); ok {
		if err := syscall.Truncate(p, int64(sz)); err != nil {
			return fs.ToErrno(err)
		}
	}

	// Mtime → backing FS (rclone handles utimensat)
	mtime, mok := in.GetMTime()
	atime, aok := in.GetATime()
	if mok || aok {
		ap := &atime
		mp := &mtime
		if !aok {
			ap = nil
		}
		if !mok {
			mp = nil
		}
		var ts [2]syscall.Timespec
		ts[0] = fuse.UtimeToTimespec(ap)
		ts[1] = fuse.UtimeToTimespec(mp)
		if err := syscall.UtimesNano(p, ts[:]); err != nil {
			return fs.ToErrno(err)
		}
	}

	// Update metadata cache + async PROPPATCH.
	// In mount_user mode uid/gid are never read back, so strip them from the
	// PROPPATCH to avoid wasting Graph API quota on useless writes.
	if len(props) > 0 {
		item, _ := n.overlay.client.cacheGet(dp)
		if m, ok := in.GetMode(); ok {
			item.Meta.Mode = m & 0777
			item.Meta.HasMode = true
		}
		if uid, ok := in.GetUID(); ok {
			item.Meta.UID = uid
		}
		if gid, ok := in.GetGID(); ok {
			item.Meta.GID = gid
		}
		n.overlay.client.cacheSetDirty(dp, item)
		if n.overlay.ownership == "mount_user" {
			delete(props, "uid")
			delete(props, "gid")
		}
		if len(props) > 0 {
			n.asyncProppatch(dp, props, n.IsDir())
		}
	}

	return n.Getattr(ctx, f, out)
}

// ── Readdir ──────────────────────────────────────────────────────────────────

func (n *OverlayNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	dp := n.davPath()
	n.debugf("Readdir path=%q", dp)

	// Fast path: serve entirely from posixfs delta cache.
	// After WarmCache this is always a hit, so Readdir never touches rclone's
	// VFS (which may need a ~250ms OneDrive round-trip per directory).
	if cached, ok := n.overlay.client.dirCacheGet(dp); ok {
		entries := make([]fuse.DirEntry, 0, len(cached))
		for _, item := range cached {
			if n.isDeleted(item.Path) {
				continue
			}
			mode := uint32(syscall.S_IFREG)
			if item.IsDir {
				mode = syscall.S_IFDIR
			}
			if item.Meta.Type == "symlink" {
				mode = syscall.S_IFLNK
			}
			entries = append(entries, fuse.DirEntry{Name: item.Name, Mode: mode})
		}
		n.debugf("Readdir path=%q → cache hit (%d entries)", dp, len(entries))
		return fs.NewListDirStream(entries), 0
	}

	// Slow path: delta cache miss (not yet warm, or dir invalidated by local
	// create/delete). Fall back to rclone backing mount + Graph API Propfind.
	n.debugf("Readdir path=%q → cache miss, falling back to rclone", dp)
	ds, errno := fs.NewLoopbackDirStream(n.backingPath())
	if errno != 0 {
		return nil, errno
	}

	var entries []fuse.DirEntry
	for ds.HasNext() {
		e, errno := ds.Next()
		if errno != 0 {
			break
		}
		// Filter entries that posixfs has already marked deleted (async Graph
		// DELETE is pending — rclone VFS still has the file in its cache).
		if n.isDeleted(n.childDavPath(e.Name)) {
			continue
		}
		entries = append(entries, e)
	}
	ds.Close()

	// Enrich symlink modes from OneDrive metadata. Propfind(depth=1) as a
	// side-effect writes dp's dir listing into the delta dir cache via
	// dirCacheSet, but that listing only reflects files already uploaded to
	// OneDrive — it misses files still in rclone's write-back queue. Invalidate
	// dp's dir cache entry immediately after so the next Readdir hits the slow
	// path and reads from rclone VFS (which includes write-back files).
	// backgroundPrefetch is intentionally removed: it stored incomplete OneDrive
	// snapshots for subdirs that had pending write-back, poisoning the cache.
	// The delta poll (every 5 min) handles cache warm for pre-existing dirs;
	// newly created dirs are always served from rclone VFS until the next poll.
	items, err := n.overlay.client.Propfind(dp, 1, n.defMeta())
	if err == nil {
		metaByName := make(map[string]Meta)
		for _, item := range items {
			if item.Name != "" {
				metaByName[item.Name] = item.Meta
			}
		}
		for i, e := range entries {
			if meta, ok := metaByName[e.Name]; ok && meta.Type == "symlink" {
				entries[i].Mode = syscall.S_IFLNK
			}
		}
		// Clear the dir cache entry Propfind just wrote — it may be incomplete.
		n.overlay.client.cacheInvalidateDir(dp)
	}

	return fs.NewListDirStream(entries), 0
}

// ── Create ───────────────────────────────────────────────────────────────────

func (n *OverlayNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	n.debugf("Create parent=%q name=%q mode=%04o", n.davPath(), name, mode&0777)
	p := filepath.Join(n.backingPath(), name)
	flags = flags &^ syscall.O_APPEND
	fd, err := syscall.Open(p, int(flags)|os.O_CREATE, mode)
	if err != nil {
		return nil, nil, 0, fs.ToErrno(err)
	}

	st := syscall.Stat_t{}
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return nil, nil, 0, fs.ToErrno(err)
	}

	node := n.RootData.NewNode(n.RootData, n.EmbeddedInode(), name, &st)
	ch := n.NewInode(ctx, node, n.stableAttr(&st))
	lf := fs.NewLoopbackFile(fd)

	out.FromStat(&st)
	out.Attr.Uid = n.overlay.defUID
	out.Attr.Gid = n.overlay.defGID

	// Async PROPPATCH for POSIX metadata (skipped for default uid/gid/mode).
	childDP := n.childDavPath(name)
	n.overlay.client.cacheSetDirty(childDP, DavItem{
		Path: childDP, Name: name,
		Meta: Meta{UID: n.overlay.defUID, GID: n.overlay.defGID, Mode: mode & 0777},
	})
	n.overlay.client.cacheInvalidateDir(n.davPath())
	n.unmarkDeleted(childDP)
	if props := n.buildProppatchProps(mode, false); props != nil {
		n.asyncProppatch(childDP, props, false)
	}

	return ch, lf, 0, 0
}

// ── Mkdir ────────────────────────────────────────────────────────────────────

func (n *OverlayNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	n.debugf("Mkdir parent=%q name=%q mode=%04o", n.davPath(), name, mode&0777)
	p := filepath.Join(n.backingPath(), name)
	childDP := n.childDavPath(name)
	// Drain any pending async deletes before creating.  Without this, the
	// background delete worker may still be removing old items at overlapping
	// paths, causing CreateFolder to fail with 400 (parent deleted) or 409
	// (old item still exists).  The flush is cheap (~0) when the queue is
	// empty, and adds a one-time ~3s cost right after a bulk rm -rf.
	n.overlay.deleteMu.Lock()
	hasPending := len(n.overlay.deleteQueue) > 0
	n.overlay.deleteMu.Unlock()
	if hasPending {
		n.overlay.flushDeletes(20)
	}

	// Always create via Graph API CreateFolder (not rclone os.Mkdir).
	//
	// Why: rclone's os.Mkdir goes through OneDrive WebDAV which frequently
	// returns recycled/stale item IDs for paths that were recently deleted.
	// Subsequent child operations (mkdir, create) fail with itemNotFound (EIO).
	// CreateFolder via Graph API always creates a fresh item ID, and
	// vfs/refresh forces rclone to pick it up synchronously.
	//
	// Retry on EIO/EEXIST/409: after a directory delete, OneDrive may still
	// show the old item briefly (eventual consistency).
	const mkdirMaxRetries = 20
	var (
		st      syscall.Stat_t
		lastErr error
	)
	for attempt := 0; attempt < mkdirMaxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(2 * time.Second)
		}

		// Create directory via Graph API.
		if err := n.overlay.client.CreateFolder(childDP); err != nil {
			if os.IsExist(err) {
				// Active item still exists on OneDrive: delete it and retry.
				if delErr := n.overlay.client.DeleteItem(childDP); delErr != nil {
					log.Printf("[posixfs] Mkdir %q step=create 409 DeleteItem: %v", p, delErr)
				}
				if n.overlay.forgetDir != nil {
					n.overlay.forgetDir(p)
					n.overlay.forgetDir(n.backingPath())
				}
				log.Printf("[posixfs] Mkdir %q step=create 409 conflict, retry %d/%d", p, attempt+1, mkdirMaxRetries)
				lastErr = err
				continue
			}
			// Non-conflict error (rate limit, network, etc.) — retry.
			log.Printf("[posixfs] Mkdir %q step=create error %v, retry %d/%d", p, err, attempt+1, mkdirMaxRetries)
			lastErr = err
			continue
		}

		// CreateFolder succeeded. Evict stale rclone Dir objects so the next
		// access (Lookup/Lstat) triggers a lazy re-read with the fresh item ID.
		// No vfs/refresh or verify needed: CreateFolder uses path-based Graph
		// API (no stale item IDs), and forgetDir ensures rclone re-reads on
		// the next kernel-triggered access.
		if n.overlay.forgetDir != nil {
			n.overlay.forgetDir(p)
			n.overlay.forgetDir(n.backingPath())
		}

		// Lstat to populate FUSE EntryOut with real inode/dev from rclone.
		// This triggers rclone's lazy re-read of the parent (forgetDir above),
		// giving us a stable inode number consistent with subsequent Lookups.
		if err := syscall.Lstat(p, &st); err != nil {
			errno := fs.ToErrno(err)
			if errno == syscall.EIO || errno == syscall.ENOENT {
				log.Printf("[posixfs] Mkdir %q step=lstat errno=%v, retry %d/%d",
					p, errno, attempt+1, mkdirMaxRetries)
				lastErr = err
				continue
			}
			return nil, errno
		}
		log.Printf("[posixfs] Mkdir %q ok (attempt %d)", p, attempt+1)
		lastErr = nil
		break
	}
	if lastErr != nil {
		return nil, fs.ToErrno(lastErr)
	}

	node := n.RootData.NewNode(n.RootData, n.EmbeddedInode(), name, &st)
	ch := n.NewInode(ctx, node, n.stableAttr(&st))

	out.FromStat(&st)
	out.Attr.Uid = n.overlay.defUID
	out.Attr.Gid = n.overlay.defGID

	// Async PROPPATCH for POSIX metadata (skipped for default uid/gid/mode).
	// childDP is already declared above the retry loop.
	n.overlay.client.cacheSetDirty(childDP, DavItem{
		Path: childDP, Name: name, IsDir: true,
		Meta: Meta{UID: n.overlay.defUID, GID: n.overlay.defGID, Mode: mode & 0777},
	})
	n.overlay.client.cacheInvalidateDir(n.davPath())
	n.unmarkDeleted(childDP)
	if props := n.buildProppatchProps(mode, true); props != nil {
		n.asyncProppatch(childDP, props, true) // dirs exist immediately in OneDrive
	}

	return ch, 0
}

// ── Unlink / Rmdir ───────────────────────────────────────────────────────────

func (n *OverlayNode) Unlink(ctx context.Context, name string) syscall.Errno {
	n.debugf("Unlink parent=%q name=%q", n.davPath(), name)
	childDP := n.childDavPath(name)
	backingFile := filepath.Join(n.backingPath(), name)

	// Verify the file exists on the backing FS before reporting success.
	if _, err := os.Lstat(backingFile); err != nil {
		n.debugf("Unlink parent=%q name=%q → %v", n.davPath(), name, err)
		return fs.ToErrno(err)
	}

	// Update caches and mask the path immediately so subsequent Lookups
	// return ENOENT. The actual deletion is deferred to the delete worker.
	n.markDeleted(childDP)
	n.overlay.client.cacheInvalidate(childDP)
	// Surgical removal: remove this one entry from parent's cached listing
	// instead of nuking the entire listing. Keeps parent cache warm for rm -rf.
	n.overlay.client.dirCacheRemoveEntry(n.davPath(), childDP)

	// Enqueue for async batch Graph API DELETE + rclone removal.
	n.overlay.deleteMu.Lock()
	n.overlay.deleteQueue[childDP] = backingFile
	n.overlay.deleteMu.Unlock()
	select {
	case n.overlay.deleteCh <- struct{}{}:
	default:
	}

	n.debugf("Unlink parent=%q name=%q → queued", n.davPath(), name)
	return 0
}

func (n *OverlayNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	childDP := n.childDavPath(name)
	n.debugf("Rmdir parent=%q name=%q childDP=%q", n.davPath(), name, childDP)
	p := filepath.Join(n.backingPath(), name)

	// Async Rmdir: mark deleted + update caches immediately, enqueue the
	// actual Graph API DELETE to the background delete worker.  Returns to
	// the kernel instantly so `rm -rf` doesn't block on N sequential API calls.
	//
	// Safe because:
	//   - markDeleted masks the path so Lookup returns ENOENT immediately.
	//   - dirCacheRemoveEntry surgically removes the entry from the parent
	//     listing so Readdir won't show it.
	//   - The delete worker handles 404s gracefully (child already gone from
	//     a parent's recursive delete = success).
	//   - Mkdir now uses Graph API CreateFolder + vfs/refresh (not rclone
	//     os.Mkdir), so stale rclone VFS state from async forget is harmless.
	n.markDeleted(childDP)
	n.overlay.client.cacheInvalidate(childDP)
	n.overlay.client.dirCacheRemoveEntry(n.davPath(), childDP)
	n.overlay.client.dirCacheEvict(childDP)

	// Enqueue for async Graph API DELETE.
	n.overlay.deleteMu.Lock()
	n.overlay.deleteQueue[childDP] = p
	n.overlay.deleteMu.Unlock()
	select {
	case n.overlay.deleteCh <- struct{}{}:
	default:
	}

	n.debugf("Rmdir parent=%q name=%q → queued", n.davPath(), name)
	return 0
}

// ── Rename ───────────────────────────────────────────────────────────────────

func (n *OverlayNode) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	n.debugf("Rename parent=%q name=%q newName=%q flags=%d", n.davPath(), name, newName, flags)
	p1 := filepath.Join(n.backingPath(), name)
	p2 := filepath.Join(n.RootData.Path, newParent.EmbeddedInode().Path(nil), newName)
	if err := syscall.Rename(p1, p2); err != nil {
		return fs.ToErrno(err)
	}

	oldDP := n.childDavPath(name)

	// Compute the new davPath.
	var newDP string
	if np, ok := newParent.(*OverlayNode); ok {
		newDP = np.childDavPath(newName)
	} else {
		// Fallback: derive from the FUSE inode path.
		newDP = newParent.EmbeddedInode().Path(nil)
		if newDP != "" {
			newDP += "/"
		}
		newDP += newName
	}

	// Migrate the item cache entry from old path to new path so the next
	// Lookup/Getattr on newDP is a cache hit with correct POSIX metadata.
	// OneDrive preserves the description field on rename, so no PATCH is needed
	// unless the metadata was dirty (unsaved) — in that case re-queue it.
	n.overlay.client.cacheRename(oldDP, newDP)
	n.overlay.client.cacheInvalidateDir(n.davPath())
	if np, ok := newParent.(*OverlayNode); ok {
		n.overlay.client.cacheInvalidateDir(np.davPath())
	}

	// If the renamed item had unsaved metadata, re-queue a PROPPATCH under its
	// new path (the old PROPPATCH target is now invalid).
	n.overlay.pendingMu.Lock()
	if entry, ok := n.overlay.pending[oldDP]; ok {
		delete(n.overlay.pending, oldDP)
		n.overlay.pending[newDP] = pendingEntry{props: entry.props, expires: entry.expires, isDir: entry.isDir}
		n.overlay.pendingMu.Unlock()
		select {
		case n.overlay.flushCh <- struct{}{}:
		default:
		}
	} else {
		n.overlay.pendingMu.Unlock()
	}

	return 0
}

// ── Symlink ──────────────────────────────────────────────────────────────────

func (n *OverlayNode) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	n.debugf("Symlink parent=%q name=%q target=%q", n.davPath(), name, target)
	p := filepath.Join(n.backingPath(), name)
	storedTarget := rewriteTargetForStore(target, n.overlay.mountPoint)

	// Create a regular file on the backing FS with human-readable content.
	// rclone doesn't support real symlinks, so we store the metadata via PROPPATCH.
	content := fmt.Sprintf("This file is a symbolic link.\nTarget: %s\n", target)
	if err := os.WriteFile(p, []byte(content), 0666); err != nil {
		return nil, fs.ToErrno(err)
	}

	st := syscall.Stat_t{}
	if err := syscall.Lstat(p, &st); err != nil {
		syscall.Unlink(p)
		return nil, fs.ToErrno(err)
	}

	// Override stat to be a symlink.
	st.Mode = (st.Mode &^ syscall.S_IFMT) | syscall.S_IFLNK

	node := n.RootData.NewNode(n.RootData, n.EmbeddedInode(), name, &st)
	ch := n.NewInode(ctx, node, n.stableAttr(&st))

	out.Attr.Mode = syscall.S_IFLNK | 0777
	out.Attr.Uid = n.overlay.defUID
	out.Attr.Gid = n.overlay.defGID
	out.Attr.Size = uint64(len(target))
	out.Attr.Nlink = 1

	// Store symlink metadata via PROPPATCH.
	childDP := n.childDavPath(name)
	props := map[string]string{
		"uid":    fmt.Sprintf("%d", n.overlay.defUID),
		"gid":    fmt.Sprintf("%d", n.overlay.defGID),
		"mode":   "777",
		"type":   "symlink",
		"target": storedTarget,
	}
	n.overlay.client.cacheSetDirty(childDP, DavItem{
		Path: childDP, Name: name,
		Meta: Meta{
			UID: n.overlay.defUID, GID: n.overlay.defGID,
			Mode: 0777, Type: "symlink", Target: storedTarget,
		},
	})
	n.overlay.client.cacheInvalidateDir(n.davPath())
	n.asyncProppatch(childDP, props, false) // symlink is a regular file in OneDrive

	return ch, 0
}

// ── Readlink ─────────────────────────────────────────────────────────────────

func (n *OverlayNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	n.debugf("Readlink path=%q", n.davPath())
	dp := n.davPath()
	meta := n.getMeta(dp)
	if meta.Type != "symlink" {
		return nil, syscall.EINVAL
	}
	target := rewriteTargetForRead(meta.Target, n.overlay.mountPoint)
	return []byte(target), 0
}

// ── Helpers for Open/Symlink path pass-through ───────────────────────────────

// Open passes through to the backing FS but handles symlinks specially.
// For symlinks (which are regular files on the backing FS), we prevent
// direct open since the kernel should follow the symlink instead.
func (n *OverlayNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	n.debugf("Open path=%q flags=0x%x", n.davPath(), flags)
	flags = flags &^ syscall.O_APPEND
	p := n.backingPath()
	f, err := syscall.Open(p, int(flags), 0)
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	lf := fs.NewLoopbackFile(f)
	return lf, 0, 0
}

// ── Mount setup ──────────────────────────────────────────────────────────────

// NewOverlayRoot creates the root node and sets up the NewNode factory.
func NewOverlayRoot(backingPath string, overlayData *OverlayData) (fs.InodeEmbedder, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(backingPath, &st); err != nil {
		return nil, fmt.Errorf("stat backing path %s: %w", backingPath, err)
	}

	root := &fs.LoopbackRoot{
		Path: backingPath,
		Dev:  uint64(st.Dev),
	}

	root.NewNode = func(rootData *fs.LoopbackRoot, parent *fs.Inode, name string, st *syscall.Stat_t) fs.InodeEmbedder {
		return &OverlayNode{
			LoopbackNode: fs.LoopbackNode{RootData: rootData},
			overlay:      overlayData,
		}
	}

	rootNode := &OverlayNode{
		LoopbackNode: fs.LoopbackNode{RootData: root},
		overlay:      overlayData,
	}
	return rootNode, nil
}

// davPathFromBackingPath strips the backing root prefix and returns the relative path.
func davPathFromBackingPath(backingRoot, fullPath string) string {
	rel, err := filepath.Rel(backingRoot, fullPath)
	if err != nil || rel == "." {
		return ""
	}
	return strings.TrimPrefix(rel, "/")
}
