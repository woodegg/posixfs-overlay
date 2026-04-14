package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// GlobalConfig is the top-level config for the posixfs multi-mount daemon.
type GlobalConfig struct {
	Rclone   GlobalRcloneConfig   `yaml:"rclone"`
	Metadata GlobalMetadataConfig `yaml:"metadata"`
	Mounts   []MountEntry         `yaml:"mounts"`
}

// GlobalRcloneConfig holds settings shared by all rclone mount processes.
type GlobalRcloneConfig struct {
	// Path to rclone.conf containing the [onedrive] remote with OAuth tokens.
	ConfigFile string `yaml:"config_file"`
	// Remote name in rclone.conf (default: "onedrive").
	Remote string `yaml:"remote"`
	// Parent directory for rclone backing mounts. Each mount gets: BackingDir/<name>-backing
	BackingDir string `yaml:"backing_dir"`
	// Parent directory for rclone VFS caches. Each mount gets: CacheDir/<name>
	CacheDir string `yaml:"cache_dir"`
	// Extra rclone mount flags passed verbatim (e.g. "--vfs-cache-mode full --transfers 8").
	Args string `yaml:"args"`
}

// GlobalMetadataConfig holds settings shared by all FUSE overlay instances.
type GlobalMetadataConfig struct {
	// Parent directory for user-facing FUSE overlays. Each mount gets: OverlayDir/<name>
	OverlayDir string `yaml:"overlay_dir"`
	// Ownership mode:
	//   mount_user — all files appear owned by the posixfs process user (default, portable)
	//   preserve   — use stored UID/GID as-is (single-machine only)
	Ownership string `yaml:"ownership"`
	// Default UID/GID for files with no stored metadata. 0 means use the posixfs process UID/GID.
	// Useful when mounting into containers where the target user has a known UID (e.g. 1001).
	DefaultUID uint32 `yaml:"default_uid"`
	DefaultGID uint32 `yaml:"default_gid"`
	// Log verbosity: "debug", "info", or "error".
	LogLevel string `yaml:"log_level"`
}

// MountEntry defines one OneDrive mount (one sandbox).
type MountEntry struct {
	// Unique name (e.g. "sandbox01"). Used to derive backing/overlay/cache paths.
	Name string `yaml:"name"`
	// OneDrive drive ID (value of --onedrive-drive-id flag).
	DriveID string `yaml:"drive_id"`
	// Sub-path within the drive (empty = root of drive).
	Path string `yaml:"path"`
	// Per-mount UID/GID override. Overrides metadata.default_uid/default_gid for this mount only.
	// 0 means fall back to the global default.
	DefaultUID uint32 `yaml:"default_uid"`
	DefaultGID uint32 `yaml:"default_gid"`
}

// BackingPath returns the rclone backing mount path for this entry.
func (e *MountEntry) BackingPath(cfg *GlobalConfig) string {
	return filepath.Join(cfg.Rclone.BackingDir, e.Name+"-backing")
}

// OverlayPath returns the user-facing FUSE overlay mount path for this entry.
func (e *MountEntry) OverlayPath(cfg *GlobalConfig) string {
	return filepath.Join(cfg.Metadata.OverlayDir, e.Name)
}

// MountCacheDir returns the rclone VFS cache directory for this entry.
func (e *MountEntry) MountCacheDir(cfg *GlobalConfig) string {
	return filepath.Join(cfg.Rclone.CacheDir, e.Name)
}

// LoadConfig reads and parses the YAML config file.
func LoadConfig(path string) (*GlobalConfig, error) {
	data, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	cfg := &GlobalConfig{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	// Expand ~ in paths
	cfg.Rclone.ConfigFile = expandHome(cfg.Rclone.ConfigFile)
	cfg.Rclone.BackingDir = expandHome(cfg.Rclone.BackingDir)
	cfg.Rclone.CacheDir = expandHome(cfg.Rclone.CacheDir)
	cfg.Metadata.OverlayDir = expandHome(cfg.Metadata.OverlayDir)

	// Defaults
	if cfg.Rclone.ConfigFile == "" {
		cfg.Rclone.ConfigFile = "/etc/rclone/rclone.conf"
	}
	if cfg.Rclone.Remote == "" {
		cfg.Rclone.Remote = "onedrive"
	}
	if cfg.Rclone.BackingDir == "" {
		cfg.Rclone.BackingDir = "/mnt/.posixfs"
	}
	if cfg.Rclone.CacheDir == "" {
		cfg.Rclone.CacheDir = "/var/cache/posixfs"
	}
	if cfg.Metadata.OverlayDir == "" {
		cfg.Metadata.OverlayDir = "/mnt/posixfs"
	}
	if cfg.Metadata.Ownership == "" {
		cfg.Metadata.Ownership = "mount_user"
	}
	if cfg.Metadata.LogLevel == "" {
		cfg.Metadata.LogLevel = "info"
	}

	return cfg, nil
}

// Validate checks required fields and logical consistency.
func (cfg *GlobalConfig) Validate() error {
	if cfg.Rclone.ConfigFile == "" {
		return fmt.Errorf("rclone.config_file is required")
	}
	if len(cfg.Mounts) == 0 {
		return fmt.Errorf("mounts list is empty — nothing to mount")
	}
	seen := make(map[string]bool)
	for i, m := range cfg.Mounts {
		if m.Name == "" {
			return fmt.Errorf("mounts[%d].name is required", i)
		}
		if m.DriveID == "" {
			return fmt.Errorf("mounts[%d] (%s): drive_id is required", i, m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("duplicate mount name %q", m.Name)
		}
		seen[m.Name] = true
	}
	return nil
}

// MountsByName returns a map from mount name to MountEntry for diff-based reload.
func (cfg *GlobalConfig) MountsByName() map[string]MountEntry {
	m := make(map[string]MountEntry, len(cfg.Mounts))
	for _, e := range cfg.Mounts {
		m[e.Name] = e
	}
	return m
}

func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}
