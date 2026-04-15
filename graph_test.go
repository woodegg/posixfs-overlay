package main

import "testing"

func TestCacheSetDirtyMarksMetadataKnown(t *testing.T) {
	c := &Client{items: make(map[string]itemCacheEntry)}
	c.cacheSetDirty("dir/link", DavItem{
		Path: "dir/link",
		Meta: Meta{Mode: 0777, Type: "symlink", Target: "hello.txt"},
	})

	item, ok := c.cacheGet("dir/link")
	if !ok {
		t.Fatal("cacheGet() = miss, want hit")
	}
	if !item.MetaKnown {
		t.Fatal("MetaKnown = false, want true for dirty local metadata")
	}
	if item.Meta.Type != "symlink" || item.Meta.Target != "hello.txt" {
		t.Fatalf("Meta = %#v, want preserved symlink metadata", item.Meta)
	}
}
