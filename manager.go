package main

import (
	"context"
	"log"
	"sync"
	"time"
)

const (
	retryMaxAttempts = 10
	retryInterval    = 30 * time.Second
)

// MountManager manages all active MountInstances.
// It supports diff-based hot-reload: unchanged mounts are never interrupted.
type MountManager struct {
	mu      sync.Mutex
	cfg     *GlobalConfig
	running map[string]*MountInstance // keyed by mount name
	ctx     context.Context
	cancel  context.CancelFunc
}

// NewMountManager creates a manager with the initial config.
func NewMountManager(cfg *GlobalConfig) *MountManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &MountManager{
		cfg:     cfg,
		running: make(map[string]*MountInstance),
		ctx:     ctx,
		cancel:  cancel,
	}
}

// StartAll starts all mounts defined in the config.
// On partial failure, mounts that started successfully remain running.
func (m *MountManager) StartAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.cfg.Mounts {
		m.startLocked(entry)
	}
}

// Reload performs a diff-based config reload (triggered by SIGHUP).
//
//   - New mounts: started
//   - Removed mounts: stopped
//   - Changed mounts (drive_id or path): stopped then restarted
//   - Unchanged mounts: left running with zero interruption
func (m *MountManager) Reload(newCfg *GlobalConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()

	newMounts := newCfg.MountsByName()
	oldMounts := m.cfg.MountsByName()

	// If global log_level changed, all mounts must restart to pick up new debug flag.
	logLevelChanged := newCfg.Metadata.LogLevel != m.cfg.Metadata.LogLevel
	if logLevelChanged {
		log.Printf("[manager] log_level changed to %q — restarting all mounts", newCfg.Metadata.LogLevel)
	}

	// Stop removed or changed mounts. Collect them first, then stop in parallel
	// and wait for all stops to complete before starting new instances.
	// Stopping asynchronously (go inst.Stop()) while immediately starting new
	// instances causes "directory already mounted" failures — the old rclone
	// backing FUSE is still live when the new one tries to mount the same path.
	var toStop []*MountInstance
	for name, inst := range m.running {
		newEntry, exists := newMounts[name]
		if !exists {
			log.Printf("[manager] removing mount %s", name)
			toStop = append(toStop, inst)
			delete(m.running, name)
			continue
		}
		oldEntry := oldMounts[name]
		if logLevelChanged ||
			newEntry.DriveID != oldEntry.DriveID || newEntry.Path != oldEntry.Path ||
			newEntry.DefaultUID != oldEntry.DefaultUID || newEntry.DefaultGID != oldEntry.DefaultGID {
			log.Printf("[manager] restarting changed mount %s (config changed)", name)
			toStop = append(toStop, inst)
			delete(m.running, name)
		}
		// else: unchanged — leave it running
	}
	if len(toStop) > 0 {
		var wg sync.WaitGroup
		for _, inst := range toStop {
			wg.Add(1)
			go func(i *MountInstance) { defer wg.Done(); i.Stop() }(inst)
		}
		wg.Wait()
	}

	// Start new or restarted mounts
	m.cfg = newCfg
	for _, entry := range newCfg.Mounts {
		if _, running := m.running[entry.Name]; !running {
			m.startLocked(entry)
		}
	}

	log.Printf("[manager] reload complete: %d mounts running", len(m.running))
}

// StopAll stops all running mounts and cancels any pending retries (called on SIGTERM/SIGINT).
func (m *MountManager) StopAll() {
	m.cancel() // unblocks all retry goroutines

	m.mu.Lock()
	defer m.mu.Unlock()

	var wg sync.WaitGroup
	for name, inst := range m.running {
		wg.Add(1)
		go func(n string, i *MountInstance) {
			defer wg.Done()
			i.Stop()
		}(name, inst)
		delete(m.running, name)
	}
	wg.Wait()
	log.Printf("[manager] all mounts stopped")
}

// startLocked starts a single mount and registers it. Must hold m.mu.
// On failure, schedules a background retry goroutine.
func (m *MountManager) startLocked(entry MountEntry) {
	inst := NewMountInstance(m.cfg, entry)
	if err := inst.Start(); err != nil {
		log.Printf("[manager] ERROR: failed to start mount %s: %v — will retry every %s (up to %d times)",
			entry.Name, err, retryInterval, retryMaxAttempts)
		go m.retryMount(entry)
		return
	}
	m.running[entry.Name] = inst
}

// retryMount retries starting a failed mount in the background.
// Gives up after retryMaxAttempts attempts or when the manager is stopped.
// Safe to call concurrently — checks for duplicate registration under lock.
func (m *MountManager) retryMount(entry MountEntry) {
	for attempt := 1; attempt <= retryMaxAttempts; attempt++ {
		select {
		case <-m.ctx.Done():
			log.Printf("[manager] retry cancelled for mount %s (manager stopping)", entry.Name)
			return
		case <-time.After(retryInterval):
		}

		// Snapshot config and check if mount still wanted / not already running.
		m.mu.Lock()
		if _, running := m.running[entry.Name]; running {
			m.mu.Unlock()
			log.Printf("[manager] retry cancelled for mount %s (already running)", entry.Name)
			return
		}
		// Check mount still present in current config (may have been removed by Reload).
		var currentEntry MountEntry
		found := false
		for _, e := range m.cfg.Mounts {
			if e.Name == entry.Name {
				currentEntry = e
				found = true
				break
			}
		}
		if !found {
			m.mu.Unlock()
			log.Printf("[manager] retry cancelled for mount %s (removed from config)", entry.Name)
			return
		}
		cfg := m.cfg
		m.mu.Unlock()

		// Start outside the lock — can take up to 30s (rclone mount timeout).
		log.Printf("[manager] retrying mount %s (attempt %d/%d)", entry.Name, attempt, retryMaxAttempts)
		inst := NewMountInstance(cfg, currentEntry)
		if err := inst.Start(); err != nil {
			log.Printf("[manager] retry %d/%d failed for mount %s: %v", attempt, retryMaxAttempts, entry.Name, err)
			continue
		}

		// Register under lock, guard against a concurrent Reload that also started it.
		m.mu.Lock()
		if _, running := m.running[entry.Name]; running {
			m.mu.Unlock()
			log.Printf("[manager] retry succeeded for mount %s but already registered — stopping duplicate", entry.Name)
			inst.Stop()
			return
		}
		m.running[entry.Name] = inst
		m.mu.Unlock()
		log.Printf("[manager] mount %s recovered on retry %d/%d", entry.Name, attempt, retryMaxAttempts)
		return
	}
	log.Printf("[manager] mount %s failed after %d retries — giving up", entry.Name, retryMaxAttempts)
}
