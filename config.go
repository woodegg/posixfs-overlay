package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	configVersion        = 2
	defaultConfigFile    = "/etc/rclone/rclone.conf"
	defaultRemote        = "onedrive"
	defaultBackingRoot   = "/mnt/.posixfs"
	defaultCacheRoot     = "/var/cache/posixfs"
	defaultOverlayRoot   = "/mnt/posixfs"
	defaultBackingSuffix = "-backing"
	defaultOwnership     = "mount_user"
	defaultLogLevel      = "info"
)

// GlobalConfig is the normalized top-level config for the posixfs multi-mount daemon.
// All defaults and path derivations are resolved during LoadConfig, so runtime code
// only consumes fully specified per-mount entries.
type GlobalConfig struct {
	Version int
	Mounts  []MountEntry
}

// MountEntry defines one fully resolved OneDrive mount.
type MountEntry struct {
	Name string

	ConfigFile string
	Remote     string
	DriveID    string
	Path       string
	Args       string

	OverlayPath string
	BackingPath string
	CacheDir    string

	Ownership  string
	DefaultUID uint32
	DefaultGID uint32
	LogLevel   string
}

type rawConfig struct {
	Version  int           `yaml:"version"`
	Defaults rawDefaults   `yaml:"defaults"`
	Mounts   []rawMountDef `yaml:"mounts"`
}

type rawDefaults struct {
	Source   rawDefaultSource   `yaml:"source"`
	Paths    rawDefaultPaths    `yaml:"paths"`
	Metadata rawDefaultMetadata `yaml:"metadata"`
}

type rawDefaultSource struct {
	ConfigFile string `yaml:"config_file"`
	Remote     string `yaml:"remote"`
	Args       string `yaml:"args"`
}

type rawDefaultPaths struct {
	OverlayRoot   string `yaml:"overlay_root"`
	BackingRoot   string `yaml:"backing_root"`
	CacheRoot     string `yaml:"cache_root"`
	BackingSuffix string `yaml:"backing_suffix"`
}

type rawDefaultMetadata struct {
	Ownership  string  `yaml:"ownership"`
	DefaultUID *uint32 `yaml:"default_uid"`
	DefaultGID *uint32 `yaml:"default_gid"`
	LogLevel   string  `yaml:"log_level"`
}

type rawMountDef struct {
	Name     string           `yaml:"name"`
	Source   rawMountSource   `yaml:"source"`
	Paths    rawMountPaths    `yaml:"paths"`
	Metadata rawMountMetadata `yaml:"metadata"`
}

type rawMountSource struct {
	ConfigFile string `yaml:"config_file"`
	Remote     string `yaml:"remote"`
	DriveID    string `yaml:"drive_id"`
	Path       string `yaml:"path"`
	Args       string `yaml:"args"`
}

type rawMountPaths struct {
	OverlayPath string `yaml:"overlay_path"`
	BackingPath string `yaml:"backing_path"`
	CacheDir    string `yaml:"cache_dir"`
}

type rawMountMetadata struct {
	Ownership  string  `yaml:"ownership"`
	DefaultUID *uint32 `yaml:"default_uid"`
	DefaultGID *uint32 `yaml:"default_gid"`
	LogLevel   string  `yaml:"log_level"`
}

// LoadConfig reads, parses, and normalizes the YAML config file.
func LoadConfig(path string) (*GlobalConfig, error) {
	data, err := os.ReadFile(expandHome(path))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var raw rawConfig
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	cfg := &GlobalConfig{Version: raw.Version}
	cfg.Mounts = normalizeMounts(raw)
	return cfg, nil
}

func normalizeMounts(raw rawConfig) []MountEntry {
	resolvedConfigFile := firstNonEmpty(expandHome(raw.Defaults.Source.ConfigFile), defaultConfigFile)
	resolvedRemote := firstNonEmpty(raw.Defaults.Source.Remote, defaultRemote)
	resolvedArgs := strings.TrimSpace(raw.Defaults.Source.Args)

	resolvedOverlayRoot := firstNonEmpty(expandHome(raw.Defaults.Paths.OverlayRoot), defaultOverlayRoot)
	resolvedBackingRoot := firstNonEmpty(expandHome(raw.Defaults.Paths.BackingRoot), defaultBackingRoot)
	resolvedCacheRoot := firstNonEmpty(expandHome(raw.Defaults.Paths.CacheRoot), defaultCacheRoot)
	resolvedBackingSuffix := firstNonEmpty(raw.Defaults.Paths.BackingSuffix, defaultBackingSuffix)

	resolvedOwnership := firstNonEmpty(raw.Defaults.Metadata.Ownership, defaultOwnership)
	resolvedDefaultUID := uint32Value(raw.Defaults.Metadata.DefaultUID)
	resolvedDefaultGID := uint32Value(raw.Defaults.Metadata.DefaultGID)
	resolvedLogLevel := firstNonEmpty(raw.Defaults.Metadata.LogLevel, defaultLogLevel)

	mounts := make([]MountEntry, 0, len(raw.Mounts))
	for _, m := range raw.Mounts {
		name := strings.TrimSpace(m.Name)

		overlayPath := firstNonEmpty(
			expandHome(m.Paths.OverlayPath),
			filepath.Join(resolvedOverlayRoot, name),
		)
		backingPath := firstNonEmpty(
			expandHome(m.Paths.BackingPath),
			filepath.Join(resolvedBackingRoot, name+resolvedBackingSuffix),
		)
		cacheDir := firstNonEmpty(
			expandHome(m.Paths.CacheDir),
			filepath.Join(resolvedCacheRoot, name),
		)

		entry := MountEntry{
			Name: name,

			ConfigFile: firstNonEmpty(expandHome(m.Source.ConfigFile), resolvedConfigFile),
			Remote:     firstNonEmpty(m.Source.Remote, resolvedRemote),
			DriveID:    strings.TrimSpace(m.Source.DriveID),
			Path:       m.Source.Path,
			Args:       strings.TrimSpace(firstNonEmpty(m.Source.Args, resolvedArgs)),

			OverlayPath: overlayPath,
			BackingPath: backingPath,
			CacheDir:    cacheDir,

			Ownership:  firstNonEmpty(m.Metadata.Ownership, resolvedOwnership),
			DefaultUID: mergeUint32(m.Metadata.DefaultUID, resolvedDefaultUID),
			DefaultGID: mergeUint32(m.Metadata.DefaultGID, resolvedDefaultGID),
			LogLevel:   firstNonEmpty(m.Metadata.LogLevel, resolvedLogLevel),
		}

		mounts = append(mounts, entry)
	}
	return mounts
}

// Validate checks required fields and logical consistency.
func (cfg *GlobalConfig) Validate() error {
	if cfg.Version != configVersion {
		return fmt.Errorf("config.version must be %d", configVersion)
	}
	if len(cfg.Mounts) == 0 {
		return fmt.Errorf("mounts list is empty — nothing to mount")
	}

	seen := make(map[string]bool, len(cfg.Mounts))
	for i, m := range cfg.Mounts {
		if m.Name == "" {
			return fmt.Errorf("mounts[%d].name is required", i)
		}
		if m.ConfigFile == "" {
			return fmt.Errorf("mounts[%d] (%s): source.config_file is required", i, m.Name)
		}
		if m.Remote == "" {
			return fmt.Errorf("mounts[%d] (%s): source.remote is required", i, m.Name)
		}
		if m.DriveID == "" {
			return fmt.Errorf("mounts[%d] (%s): source.drive_id is required", i, m.Name)
		}
		if m.OverlayPath == "" {
			return fmt.Errorf("mounts[%d] (%s): resolved overlay path is empty", i, m.Name)
		}
		if m.BackingPath == "" {
			return fmt.Errorf("mounts[%d] (%s): resolved backing path is empty", i, m.Name)
		}
		if m.CacheDir == "" {
			return fmt.Errorf("mounts[%d] (%s): resolved cache dir is empty", i, m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("duplicate mount name %q", m.Name)
		}
		if !isValidOwnership(m.Ownership) {
			return fmt.Errorf("mounts[%d] (%s): invalid ownership %q", i, m.Name, m.Ownership)
		}
		if !isValidLogLevel(m.LogLevel) {
			return fmt.Errorf("mounts[%d] (%s): invalid log_level %q", i, m.Name, m.LogLevel)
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

func firstNonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func uint32Value(v *uint32) uint32 {
	if v == nil {
		return 0
	}
	return *v
}

func mergeUint32(v *uint32, fallback uint32) uint32 {
	if v != nil {
		return *v
	}
	return fallback
}

func isValidOwnership(v string) bool {
	switch v {
	case "mount_user", "preserve":
		return true
	default:
		return false
	}
}

func isValidLogLevel(v string) bool {
	switch v {
	case "debug", "info", "error":
		return true
	default:
		return false
	}
}
