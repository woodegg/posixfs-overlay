package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RcloneManager manages the lifecycle of one rclone mount subprocess.
// rclone is launched with --config pointing to the shared rclone.conf and
// --onedrive-drive-id targeting a specific drive.  No JWT or WebDAV involved.
type RcloneManager struct {
	configFile string // path to rclone.conf
	remote     string // remote name (e.g. "onedrive")
	driveID    string // OneDrive drive ID (--onedrive-drive-id)
	drivePath  string // sub-path in drive (empty = root)
	backingDir string // where to mount (e.g. /mnt/.posixfs/sandbox01-backing)
	cacheDir   string // per-mount VFS cache dir
	extraArgs  []string

	mu     sync.Mutex
	cmd    *exec.Cmd
	rcAddr string // 127.0.0.1:PORT for rclone RC API (set in Start)
}

// NewRcloneManager creates a manager for one mount.
func NewRcloneManager(configFile, remote, driveID, drivePath, backingDir, cacheDir string, extraArgs []string) *RcloneManager {
	return &RcloneManager{
		configFile: configFile,
		remote:     remote,
		driveID:    driveID,
		drivePath:  drivePath,
		backingDir: backingDir,
		cacheDir:   cacheDir,
		extraArgs:  extraArgs,
	}
}

// buildArgs constructs the rclone mount command arguments.
// rcAddr must be set before calling (done in Start).
func (rm *RcloneManager) buildArgs() []string {
	// Remote argument: "remoteName:" or "remoteName:path"
	remoteArg := rm.remote + ":"
	if rm.drivePath != "" {
		remoteArg = rm.remote + ":" + strings.TrimPrefix(rm.drivePath, "/")
	}

	args := []string{
		"mount",
		"--config", rm.configFile,
		"--onedrive-drive-id", rm.driveID,
		"--cache-dir", rm.cacheDir,
		"--allow-other",
		"--rc", "--rc-no-auth", "--rc-addr", rm.rcAddr,
		remoteArg,
		rm.backingDir,
	}

	// Extra flags from config (--vfs-cache-mode, --transfers, etc.)
	args = append(args, rm.extraArgs...)
	return args
}

// Start launches rclone mount as a subprocess.
func (rm *RcloneManager) Start() error {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	if err := os.MkdirAll(rm.backingDir, 0755); err != nil {
		return fmt.Errorf("create backing dir %s: %w", rm.backingDir, err)
	}
	if err := os.MkdirAll(rm.cacheDir, 0755); err != nil {
		return fmt.Errorf("create cache dir %s: %w", rm.cacheDir, err)
	}

	// Allocate a free port for the rclone RC API.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("allocate RC port: %w", err)
	}
	rm.rcAddr = ln.Addr().String()
	ln.Close()

	args := rm.buildArgs()
	rm.cmd = exec.Command("rclone", args...)
	rm.cmd.Stdout = os.Stdout
	rm.cmd.Stderr = os.Stderr

	if err := rm.cmd.Start(); err != nil {
		rm.cmd = nil
		return fmt.Errorf("start rclone: %w", err)
	}

	log.Printf("rclone started (PID %d): drive_id=%s path=%q backing=%s",
		rm.cmd.Process.Pid, rm.driveID, rm.drivePath, rm.backingDir)
	return nil
}

// Stop gracefully stops rclone, waiting up to 5 minutes for VFS cache flush.
func (rm *RcloneManager) Stop() {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	if rm.cmd == nil || rm.cmd.Process == nil {
		return
	}

	log.Printf("stopping rclone (PID %d), waiting for VFS cache flush...", rm.cmd.Process.Pid)
	rm.cmd.Process.Signal(syscall.SIGTERM)

	done := make(chan error, 1)
	go func() { done <- rm.cmd.Wait() }()
	select {
	case <-done:
		log.Printf("rclone (backing %s) exited gracefully", rm.backingDir)
	case <-time.After(5 * time.Minute):
		log.Printf("WARNING: rclone (backing %s) did not exit in 5 min, force killing", rm.backingDir)
		rm.cmd.Process.Kill()
		<-done
	}

	// Safety: lazy unmount in case rclone left the backing mount active
	exec.Command("fusermount3", "-uz", rm.backingDir).Run()
	rm.cmd = nil
}

// WaitForMount polls until the backing directory is a mount point.
func (rm *RcloneManager) WaitForMount(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if isMountPoint(rm.backingDir) {
			log.Printf("rclone backing mount ready: %s", rm.backingDir)
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("rclone backing mount not ready after %s: %s", timeout, rm.backingDir)
}

// WatchHealth signals when rclone exits unexpectedly.
func (rm *RcloneManager) WatchHealth(done <-chan struct{}) <-chan error {
	ch := make(chan error, 1)
	go func() {
		rm.mu.Lock()
		cmd := rm.cmd
		rm.mu.Unlock()
		if cmd == nil {
			ch <- fmt.Errorf("rclone not started")
			return
		}
		err := cmd.Wait()
		select {
		case <-done:
			// Intentional shutdown — not an error
		default:
			ch <- fmt.Errorf("rclone exited unexpectedly: %v", err)
		}
	}()
	return ch
}

// ForgetDir calls the rclone RC vfs/forget endpoint to lazily invalidate
// the VFS dir cache for absPath and all descendants.  The invalidation is
// deferred — rclone re-reads from OneDrive on the NEXT access.  Use
// RefreshDir when you need the cache to be updated synchronously.
//
// absPath is the absolute path on the host backing filesystem (e.g.
// /mnt/.posixfs/sandbox01-backing/MyDrive/ProjectY/myvenv).  It is converted to
// a VFS-relative path by stripping the backingDir prefix.
func (rm *RcloneManager) ForgetDir(absPath string) error {
	return rm.rcPost("/vfs/forget", absPath, "vfs/forget")
}

// RefreshDir calls the rclone RC vfs/refresh endpoint to SYNCHRONOUSLY re-read
// the directory listing from OneDrive and update rclone's in-memory cache.
// Unlike ForgetDir (lazy), this blocks until rclone has fetched fresh item IDs.
// Use this after creating a directory via the Graph API so that rclone
// immediately has the correct item ID for the new directory before the next
// FUSE operation reads it.
func (rm *RcloneManager) RefreshDir(absPath string) error {
	return rm.rcPost("/vfs/refresh", absPath, "vfs/refresh")
}

// rcPost is a shared helper for ForgetDir and RefreshDir.
func (rm *RcloneManager) rcPost(endpoint, absPath, label string) error {
	rm.mu.Lock()
	rcAddr := rm.rcAddr
	rm.mu.Unlock()

	if rcAddr == "" {
		return fmt.Errorf("rclone RC not ready")
	}

	relPath := strings.TrimPrefix(absPath, rm.backingDir)
	relPath = strings.TrimPrefix(relPath, "/")

	body, _ := json.Marshal(map[string]string{"dir": relPath})
	resp, err := http.Post("http://"+rcAddr+"/"+strings.TrimPrefix(endpoint, "/"), "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("rclone RC %s: %w", label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rclone RC %s status %d", label, resp.StatusCode)
	}
	log.Printf("rclone RC %s ok: %q", label, relPath)
	return nil
}

// isMountPoint checks if a path is a mount point by comparing device IDs with its parent.
func isMountPoint(path string) bool {
	var st1, st2 syscall.Stat_t
	if err := syscall.Stat(path, &st1); err != nil {
		return false
	}
	parent := filepath.Dir(path)
	if err := syscall.Stat(parent, &st2); err != nil {
		return false
	}
	return st1.Dev != st2.Dev
}

// cleanStaleMount runs fusermount3 -uz on a path if it appears to be a stale FUSE mount.
func cleanStaleMount(path, label string) {
	for attempt := 0; attempt < 3; attempt++ {
		_, err := os.Stat(path)
		if err == nil {
			return // accessible, not stale
		}
		if !isTransportError(err) && !os.IsPermission(err) {
			return // ENOENT or other non-stale error
		}
		log.Printf("cleaning stale %s mount at %s (attempt %d)", label, path, attempt+1)
		exec.Command("fusermount3", "-uz", path).Run()
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
}

// isTransportError checks for "transport endpoint is not connected" (ENOTCONN).
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	if pe, ok := err.(*os.PathError); ok {
		if errno, ok := pe.Err.(syscall.Errno); ok {
			return errno == syscall.ENOTCONN
		}
	}
	return false
}

// parseExtraArgs splits the args string from config into a slice of flags.
func parseExtraArgs(args string) []string {
	if args == "" {
		return nil
	}
	return strings.Fields(args)
}
