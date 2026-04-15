package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func BenchmarkConfigLoadAndValidate(b *testing.B) {
	path := writeBenchmarkConfig(b, benchmarkConfigYAML(1))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg, err := LoadConfig(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkConfigLoadAndValidate50Mounts(b *testing.B) {
	path := writeBenchmarkConfig(b, benchmarkConfigYAML(50))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg, err := LoadConfig(path)
		if err != nil {
			b.Fatal(err)
		}
		if err := cfg.Validate(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseDescription(b *testing.B) {
	desc := "[webdav] uid=1234 gid=5678 mode=755 type=symlink target=dir with spaces/file.txt"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = parseDescription(desc)
	}
}

func BenchmarkParseDescriptionWithHTML(b *testing.B) {
	desc := "[webdav] uid=1234 gid=5678 mode=755 type=symlink target=dir&amp;subdir/file&lt;1&gt;.txt"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = parseDescription(desc)
	}
}

func BenchmarkBuildDescription(b *testing.B) {
	meta := Meta{
		UID:     1001,
		GID:     1002,
		Mode:    0777,
		HasMode: true,
		Type:    "symlink",
		Target:  "../target with spaces.txt",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = buildDescription(meta)
	}
}

func BenchmarkCacheSetDirty(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := &Client{items: make(map[string]itemCacheEntry)}
		c.cacheSetDirty("dir/link", DavItem{
			Path: "dir/link",
			Name: "link",
			Meta: Meta{Mode: 0777, Type: "symlink", Target: "hello.txt"},
		})
	}
}

func BenchmarkCacheGetHot(b *testing.B) {
	c := &Client{items: make(map[string]itemCacheEntry), dirCacheTime: time.Hour}
	c.cacheSetDirty("dir/file", DavItem{
		Path:      "dir/file",
		Name:      "file",
		MetaKnown: true,
		Meta:      Meta{Mode: 0600},
	})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := c.cacheGet("dir/file"); !ok {
			b.Fatal("cache miss")
		}
	}
}

func BenchmarkDirCacheGetHot100Entries(b *testing.B) {
	c := &Client{dirs: make(map[string]dirCacheEntry), dirCacheTime: time.Hour}
	items := make([]DavItem, 100)
	for i := range items {
		items[i] = DavItem{
			Path:      "dir/file",
			Name:      "file",
			MetaKnown: true,
			Meta:      Meta{Mode: 0644},
		}
	}
	c.dirCacheSet("dir", items)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, ok := c.dirCacheGet("dir")
		if !ok || len(got) != 100 {
			b.Fatal("dir cache miss")
		}
	}
}

func BenchmarkDirCacheRemoveEntry100Entries(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c := &Client{dirs: make(map[string]dirCacheEntry), dirCacheTime: time.Hour}
		items := make([]DavItem, 100)
		for j := range items {
			name := "file-" + strconvItoa(j)
			items[j] = DavItem{Path: "dir/" + name, Name: name}
		}
		c.dirCacheSet("dir", items)
		c.dirCacheRemoveEntry("dir", "dir/file-50")
	}
}

func BenchmarkMountsByName50(b *testing.B) {
	cfg, err := LoadConfig(writeBenchmarkConfig(b, benchmarkConfigYAML(50)))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := cfg.MountsByName()
		if len(m) != 50 {
			b.Fatal("unexpected mount count")
		}
	}
}

func writeBenchmarkConfig(tb testing.TB, content string) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		tb.Fatal(err)
	}
	return path
}

func benchmarkConfigYAML(mountCount int) string {
	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("defaults:\n")
	b.WriteString("  source:\n")
	b.WriteString("    config_file: /etc/rclone/rclone.conf\n")
	b.WriteString("    remote: onedrive\n")
	b.WriteString("    args: >\n")
	b.WriteString("      --vfs-cache-mode writes\n")
	b.WriteString("      --dir-cache-time 5m\n")
	b.WriteString("      --vfs-write-back 2s\n")
	b.WriteString("  paths:\n")
	b.WriteString("    overlay_root: /mnt/cloud\n")
	b.WriteString("    backing_root: /mnt/.posixfs\n")
	b.WriteString("    cache_root: /var/cache/posixfs\n")
	b.WriteString("    backing_suffix: -backing\n")
	b.WriteString("  metadata:\n")
	b.WriteString("    ownership: mount_user\n")
	b.WriteString("    default_uid: 1001001\n")
	b.WriteString("    default_gid: 1001001\n")
	b.WriteString("    log_level: info\n")
	b.WriteString("mounts:\n")
	for i := 0; i < mountCount; i++ {
		b.WriteString("  - name: sandbox")
		b.WriteString(strconvItoa(i))
		b.WriteString("\n")
		b.WriteString("    source:\n")
		b.WriteString("      drive_id: b!drive")
		b.WriteString(strconvItoa(i))
		b.WriteString("\n")
		b.WriteString("      path: Projects/team-")
		b.WriteString(strconvItoa(i))
		b.WriteString("\n")
	}
	return b.String()
}

func strconvItoa(v int) string {
	return strconv.Itoa(v)
}
