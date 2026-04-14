package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// MountInstance manages one complete posixfs mount:
//   - one rclone subprocess (backing mount)
//   - one FUSE overlay server (user-facing mount)
//   - one Graph API client (metadata)
type MountInstance struct {
	name   string
	cfg    *GlobalConfig
	entry  MountEntry
	cancel context.CancelFunc

	rclone *RcloneManager
	client *Client
	server *fuse.Server
}

// NewMountInstance creates a MountInstance but does not start it.
func NewMountInstance(cfg *GlobalConfig, entry MountEntry) *MountInstance {
	return &MountInstance{
		name:  entry.Name,
		cfg:   cfg,
		entry: entry,
	}
}

// Start launches rclone, waits for the backing mount, then starts the FUSE overlay.
func (m *MountInstance) Start() error {
	backingPath := m.entry.BackingPath(m.cfg)
	overlayPath := m.entry.OverlayPath(m.cfg)
	cacheDir := m.entry.MountCacheDir(m.cfg)

	// Ensure mount directories exist
	if err := os.MkdirAll(backingPath, 0755); err != nil {
		return fmt.Errorf("[%s] create backing dir: %w", m.name, err)
	}
	if err := os.MkdirAll(overlayPath, 0755); err != nil {
		return fmt.Errorf("[%s] create overlay dir: %w", m.name, err)
	}

	// Clean stale FUSE mounts from a previous crash (overlay first, then backing)
	cleanStaleMount(overlayPath, m.name+"/overlay")
	cleanStaleMount(backingPath, m.name+"/backing")

	// Lock overlay dir before attempting mount.
	// If anything below fails, the directory stays mode 0000, preventing
	// containers from writing directly to the host filesystem instead of OneDrive.
	// When FUSE is active the kernel routes all VFS ops to the daemon, so the
	// underlying directory mode is irrelevant. The dir is unlocked again only
	// on successful Start (FUSE mount succeeded) or when the LXC disk device
	// is set up — not by posixfs itself, which leaves it 0000 on Stop too.
	if err := os.Chmod(overlayPath, 0000); err != nil {
		log.Printf("[%s] WARNING: could not lock overlay dir: %v", m.name, err)
	}

	// Clean stale rclone VFS cache (zombie dirty files block uploads)
	if _, err := os.Stat(cacheDir); err == nil {
		log.Printf("[%s] cleaning rclone VFS cache at %s", m.name, cacheDir)
		os.RemoveAll(cacheDir)
	}

	// Start rclone mount
	m.rclone = NewRcloneManager(
		m.cfg.Rclone.ConfigFile,
		m.cfg.Rclone.Remote,
		m.entry.DriveID,
		m.entry.Path,
		backingPath,
		cacheDir,
		parseExtraArgs(m.cfg.Rclone.Args),
	)
	if err := m.rclone.Start(); err != nil {
		return fmt.Errorf("[%s] rclone start: %w", m.name, err)
	}

	// Wait for rclone to be ready
	if err := m.rclone.WaitForMount(30 * time.Second); err != nil {
		m.rclone.Stop()
		return fmt.Errorf("[%s] rclone mount timeout: %w", m.name, err)
	}

	// Build Graph API client
	m.client = NewClient(
		m.entry.DriveID,
		m.cfg.Rclone.ConfigFile,
		m.cfg.Rclone.Remote,
		0, // dirCacheTime=0 means write-invalidation only (no TTL)
	)

	// Set up FUSE overlay — resolve default UID/GID:
	// per-mount > global metadata config > posixfs process UID/GID
	uid := m.cfg.Metadata.DefaultUID
	gid := m.cfg.Metadata.DefaultGID
	if m.entry.DefaultUID != 0 {
		uid = m.entry.DefaultUID
	}
	if m.entry.DefaultGID != 0 {
		gid = m.entry.DefaultGID
	}
	if uid == 0 {
		uid = uint32(os.Getuid())
	}
	if gid == 0 {
		gid = uint32(os.Getgid())
	}
	// Context for this mount's goroutines — created early so delta sync
	// and watchdog goroutines can be cancelled on Stop().
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	overlayData := &OverlayData{
		client:      m.client,
		name:        m.name,
		mountPoint:  overlayPath,
		backingPath: backingPath,
		defUID:      uid,
		defGID:      gid,
		ownership:   m.cfg.Metadata.Ownership,
		debug:       m.cfg.Metadata.LogLevel == "debug",
		pending:     make(map[string]pendingEntry),
		flushCh:     make(chan struct{}, 1),
		deleteQueue: make(map[string]string),
		deleteCh:    make(chan struct{}, 1),
		deleted:     make(map[string]struct{}),
		forgetDir:   m.rclone.ForgetDir,
		refreshDir:  m.rclone.RefreshDir,
	}
	overlayData.StartFlushWorker(ctx)
	overlayData.StartDeleteWorker(ctx)
	// Start delta sync: warm entire metadata cache on mount, then poll every 5min.
	overlayData.StartDeltaSync(ctx, 5*time.Minute)

	root, err := NewOverlayRoot(backingPath, overlayData)
	if err != nil {
		m.rclone.Stop()
		return fmt.Errorf("[%s] overlay root: %w", m.name, err)
	}

	attrTTL := 5 * time.Second
	entryTTL := 5 * time.Second
	opts := &fs.Options{
		AttrTimeout:     &attrTTL,
		EntryTimeout:    &entryTTL,
		NullPermissions: true, // allow mode 0000 — go-fuse otherwise replaces it with 0644
		MountOptions: fuse.MountOptions{
			AllowOther: true,
			FsName:     "posixfs-" + m.name,
			Name:       "posixfs",
			Debug:      m.cfg.Metadata.LogLevel == "debug",
		},
	}

	m.server, err = fs.Mount(overlayPath, root, opts)
	if err != nil {
		m.rclone.Stop()
		return fmt.Errorf("[%s] FUSE mount: %w", m.name, err)
	}

	// Watch rclone health — restart this mount if rclone dies unexpectedly
	rcloneDied := m.rclone.WatchHealth(ctx.Done())
	go func() {
		select {
		case <-ctx.Done():
			return
		case err := <-rcloneDied:
			if err != nil {
				log.Printf("[%s] ERROR: %v — stopping mount", m.name, err)
				m.Stop()
			}
		}
	}()

	log.Printf("[%s] mounted: backing=%s overlay=%s drive_id=%s",
		m.name, backingPath, overlayPath, m.entry.DriveID)
	return nil
}

// Stop unmounts the FUSE overlay and stops rclone.
func (m *MountInstance) Stop() {
	if m.cancel != nil {
		m.cancel()
	}

	overlayPath := m.entry.OverlayPath(m.cfg)
	if m.server != nil {
		log.Printf("[%s] unmounting overlay...", m.name)
		unmountDone := make(chan error, 1)
		go func() { unmountDone <- m.server.Unmount() }()
		select {
		case err := <-unmountDone:
			if err != nil {
				log.Printf("[%s] WARNING: overlay unmount error: %v — forcing lazy unmount", m.name, err)
				exec.Command("fusermount3", "-uz", overlayPath).Run()
			}
		case <-time.After(10 * time.Second):
			log.Printf("[%s] WARNING: overlay unmount timed out — forcing lazy unmount", m.name)
			exec.Command("fusermount3", "-uz", overlayPath).Run()
		}
		m.server = nil
	}

	if m.rclone != nil {
		m.rclone.Stop()
		m.rclone = nil
	}

	// Lock the overlay dir so containers cannot write to it directly while
	// posixfs is not running.  mode 0000 root:root blocks all non-root access;
	// the container's "root" is host UID 1000000, so it is also denied.
	if err := os.Chmod(overlayPath, 0000); err != nil {
		log.Printf("[%s] WARNING: could not lock overlay dir after stop: %v", m.name, err)
	}

	log.Printf("[%s] stopped", m.name)
}
