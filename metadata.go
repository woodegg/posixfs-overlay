package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Meta holds POSIX metadata parsed from the WebDAV description field.
type Meta struct {
	UID     uint32
	GID     uint32
	Mode    uint32 // permission bits only, e.g. 0755
	HasMode bool   // true when mode was explicitly stored (distinguishes mode=0 from "not set")
	Type    string // "symlink" or ""
	Target  string // symlink target path (raw, as stored)
}

var (
	reWebDAVPrefix = regexp.MustCompile(`\[webdav\]`)
	reKV           = regexp.MustCompile(`(\w+)=(\S+)`)
)

// htmlDecode decodes basic HTML entities found in XML description text.
func htmlDecode(s string) string {
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", "\"")
	s = strings.ReplaceAll(s, "&#39;", "'")
	return s
}

// parseDescription parses the OneDrive description field into a Meta struct.
// Format: "[webdav] uid=1000 gid=1000 mode=755 [type=symlink target=/path]"
// Defaults: uid/gid=65534 (nobody), mode=644
func parseDescription(desc string) Meta {
	desc = htmlDecode(strings.TrimSpace(desc))
	m := Meta{
		UID:  65534,
		GID:  65534,
		Mode: 0644,
	}
	if !reWebDAVPrefix.MatchString(desc) {
		return m
	}
	matches := reKV.FindAllStringSubmatch(desc, -1)
	for _, match := range matches {
		key := match[1]
		val := match[2]
		switch key {
		case "uid":
			if v, err := strconv.ParseUint(val, 10, 32); err == nil {
				m.UID = uint32(v)
			}
		case "gid":
			if v, err := strconv.ParseUint(val, 10, 32); err == nil {
				m.GID = uint32(v)
			}
		case "mode":
			if v, err := strconv.ParseUint(val, 8, 32); err == nil {
				m.Mode = uint32(v)
				m.HasMode = true
			}
		case "type":
			m.Type = val
		case "target":
			// target may contain spaces — grab everything after "target="
			idx := strings.Index(desc, "target=")
			if idx >= 0 {
				m.Target = strings.TrimSpace(desc[idx+len("target="):])
			}
		}
	}
	return m
}

// buildDescription serialises a Meta back into the description string.
func buildDescription(m Meta) string {
	s := fmt.Sprintf("[webdav] uid=%d gid=%d mode=%o", m.UID, m.GID, m.Mode)
	if m.Type == "symlink" {
		s += fmt.Sprintf(" type=symlink target=%s", m.Target)
	}
	return s
}

// rewriteTargetForRead returns the symlink target as-is.
// No rewriting — external paths (/tmp/test.txt) and internal paths
// (/mnt/MyDrive/Buckets/file.txt) are both stored and returned verbatim.
// Relative symlinks (../file.txt) are always portable.
func rewriteTargetForRead(target, mountPoint string) string {
	return target
}

// rewriteTargetForStore returns the symlink target as-is.
// No rewriting — the exact path the user specified is stored in OneDrive.
func rewriteTargetForStore(target, mountPoint string) string {
	return target
}
