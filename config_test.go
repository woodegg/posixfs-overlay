package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigNormalizesDefaultsAndDerivedPaths(t *testing.T) {
	cfg := loadConfigForTest(t, `
version: 2
defaults:
  source:
    config_file: /etc/rclone/shared.conf
    remote: onedrive
    args: >
      --vfs-cache-mode writes
      --dir-cache-time 5m
  paths:
    overlay_root: /mnt/cloud
    backing_root: /mnt/.posixfs
    cache_root: /var/cache/posixfs
  metadata:
    ownership: mount_user
    default_uid: 1001001
    default_gid: 1001001
    log_level: info
mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123
      path: ""
`)

	if got, want := len(cfg.Mounts), 1; got != want {
		t.Fatalf("len(cfg.Mounts) = %d, want %d", got, want)
	}

	m := cfg.Mounts[0]
	if m.ConfigFile != "/etc/rclone/shared.conf" {
		t.Fatalf("ConfigFile = %q, want /etc/rclone/shared.conf", m.ConfigFile)
	}
	if m.Remote != "onedrive" {
		t.Fatalf("Remote = %q, want onedrive", m.Remote)
	}
	if m.DriveID != "b!abc123" {
		t.Fatalf("DriveID = %q, want b!abc123", m.DriveID)
	}
	if m.OverlayPath != "/mnt/cloud/sandbox01" {
		t.Fatalf("OverlayPath = %q, want /mnt/cloud/sandbox01", m.OverlayPath)
	}
	if m.BackingPath != "/mnt/.posixfs/sandbox01-backing" {
		t.Fatalf("BackingPath = %q, want /mnt/.posixfs/sandbox01-backing", m.BackingPath)
	}
	if m.CacheDir != "/var/cache/posixfs/sandbox01" {
		t.Fatalf("CacheDir = %q, want /var/cache/posixfs/sandbox01", m.CacheDir)
	}
	if m.DefaultUID != 1001001 || m.DefaultGID != 1001001 {
		t.Fatalf("DefaultUID/DefaultGID = %d/%d, want 1001001/1001001", m.DefaultUID, m.DefaultGID)
	}
	if strings.TrimSpace(m.Args) != "--vfs-cache-mode writes --dir-cache-time 5m" {
		t.Fatalf("Args = %q", m.Args)
	}
}

func TestLoadConfigRespectsPerMountOverrides(t *testing.T) {
	cfg := loadConfigForTest(t, `
version: 2
defaults:
  source:
    config_file: /etc/rclone/shared.conf
    remote: onedrive
    args: --vfs-cache-mode writes
  paths:
    overlay_root: /mnt/cloud
    backing_root: /mnt/.posixfs
    cache_root: /var/cache/posixfs
    backing_suffix: -vfs
  metadata:
    ownership: mount_user
    default_uid: 1001001
    default_gid: 1001001
    log_level: info
mounts:
  - name: sandbox02
    source:
      config_file: /etc/rclone/other.conf
      remote: shared
      drive_id: b!def456
      path: Projects/team-a
      args: --transfers 8
    paths:
      overlay_path: /mnt/custom/sandbox02
      backing_path: /srv/posixfs/backing02
      cache_dir: /srv/cache/posixfs02
    metadata:
      ownership: preserve
      default_uid: 0
      default_gid: 0
      log_level: debug
`)

	m := cfg.Mounts[0]
	if m.ConfigFile != "/etc/rclone/other.conf" || m.Remote != "shared" {
		t.Fatalf("source override failed: %+v", m)
	}
	if m.Path != "Projects/team-a" {
		t.Fatalf("Path = %q, want Projects/team-a", m.Path)
	}
	if m.Args != "--transfers 8" {
		t.Fatalf("Args = %q, want --transfers 8", m.Args)
	}
	if m.OverlayPath != "/mnt/custom/sandbox02" || m.BackingPath != "/srv/posixfs/backing02" || m.CacheDir != "/srv/cache/posixfs02" {
		t.Fatalf("path overrides failed: %+v", m)
	}
	if m.Ownership != "preserve" || m.LogLevel != "debug" {
		t.Fatalf("metadata override failed: %+v", m)
	}
	if m.DefaultUID != 0 || m.DefaultGID != 0 {
		t.Fatalf("uid/gid override failed: %+v", m)
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "missing version",
			content: `
mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123
`,
			wantErr: "config.version must be 2",
		},
		{
			name: "duplicate names",
			content: `
version: 2
mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123
  - name: sandbox01
    source:
      drive_id: b!def456
`,
			wantErr: "duplicate mount name",
		},
		{
			name: "invalid ownership",
			content: `
version: 2
mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123
    metadata:
      ownership: broken
`,
			wantErr: "invalid ownership",
		},
		{
			name: "invalid log level",
			content: `
version: 2
mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123
    metadata:
      log_level: noisy
`,
			wantErr: "invalid log_level",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(strings.TrimSpace(tt.content)+"\n"), 0644); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig returned parse error: %v", err)
			}
			err = cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadConfigAppliesBuiltInDefaultsAndExpandsHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	cfg := loadConfigForTest(t, `
version: 2
defaults:
  source:
    config_file: ~/.config/rclone/rclone.conf
  paths:
    overlay_root: ~/mnt/overlay
mounts:
  - name: sandbox03
    source:
      drive_id: b!ghi789
`)

	m := cfg.Mounts[0]
	if m.ConfigFile != filepath.Join(home, ".config/rclone/rclone.conf") {
		t.Fatalf("ConfigFile = %q", m.ConfigFile)
	}
	if m.Remote != "onedrive" {
		t.Fatalf("Remote = %q, want onedrive", m.Remote)
	}
	if m.Args != "" {
		t.Fatalf("Args = %q, want empty string", m.Args)
	}
	if m.OverlayPath != filepath.Join(home, "mnt/overlay", "sandbox03") {
		t.Fatalf("OverlayPath = %q", m.OverlayPath)
	}
	if m.BackingPath != "/mnt/.posixfs/sandbox03-backing" {
		t.Fatalf("BackingPath = %q", m.BackingPath)
	}
	if m.CacheDir != "/var/cache/posixfs/sandbox03" {
		t.Fatalf("CacheDir = %q", m.CacheDir)
	}
	if m.Ownership != "mount_user" || m.LogLevel != "info" {
		t.Fatalf("Ownership/LogLevel = %q/%q", m.Ownership, m.LogLevel)
	}
}

func loadConfigForTest(t *testing.T, content string) *GlobalConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(strings.TrimSpace(content)+"\n"), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return cfg
}
