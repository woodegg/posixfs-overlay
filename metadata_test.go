package main

import "testing"

func TestParseDescriptionModeZeroAndSymlink(t *testing.T) {
	meta := parseDescription("[webdav] uid=123 gid=456 mode=0 type=symlink target=dir with spaces/file.txt")

	if meta.UID != 123 || meta.GID != 456 {
		t.Fatalf("UID/GID = %d/%d, want 123/456", meta.UID, meta.GID)
	}
	if meta.Mode != 0 || !meta.HasMode {
		t.Fatalf("Mode/HasMode = %o/%v, want 0/true", meta.Mode, meta.HasMode)
	}
	if meta.Type != "symlink" {
		t.Fatalf("Type = %q, want symlink", meta.Type)
	}
	if meta.Target != "dir with spaces/file.txt" {
		t.Fatalf("Target = %q", meta.Target)
	}
}

func TestBuildDescriptionRoundTrip(t *testing.T) {
	in := Meta{
		UID:     1001,
		GID:     1002,
		Mode:    0600,
		HasMode: true,
		Type:    "symlink",
		Target:  "../target.txt",
	}

	desc := buildDescription(in)
	out := parseDescription(desc)

	if out.UID != in.UID || out.GID != in.GID {
		t.Fatalf("UID/GID round trip = %d/%d, want %d/%d", out.UID, out.GID, in.UID, in.GID)
	}
	if out.Mode != in.Mode || !out.HasMode {
		t.Fatalf("Mode/HasMode round trip = %o/%v, want %o/true", out.Mode, out.HasMode, in.Mode)
	}
	if out.Type != in.Type || out.Target != in.Target {
		t.Fatalf("Type/Target round trip = %q/%q, want %q/%q", out.Type, out.Target, in.Type, in.Target)
	}
}
