package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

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

func TestCacheRenamePreservesCleanState(t *testing.T) {
	c := &Client{items: make(map[string]itemCacheEntry)}
	c.items["old/name"] = itemCacheEntry{
		item: DavItem{
			Path:      "old/name",
			Name:      "name",
			MetaKnown: false,
		},
		dirty: false,
	}

	c.cacheRename("old/name", "new/renamed")

	entry, ok := c.items["new/renamed"]
	if !ok {
		t.Fatal("renamed entry missing from cache")
	}
	if entry.dirty {
		t.Fatal("renamed clean entry became dirty")
	}
	if entry.item.Path != "new/renamed" || entry.item.Name != "renamed" {
		t.Fatalf("renamed item = %#v, want updated path/name", entry.item)
	}
	if _, ok := c.items["old/name"]; ok {
		t.Fatal("old cache entry still present after rename")
	}
}

func TestCacheRenamePreservesDirtyState(t *testing.T) {
	c := &Client{items: make(map[string]itemCacheEntry)}
	c.items["old/link"] = itemCacheEntry{
		item: DavItem{
			Path:      "old/link",
			Name:      "link",
			MetaKnown: true,
			Meta:      Meta{Type: "symlink", Target: "hello.txt"},
		},
		dirty: true,
	}

	c.cacheRename("old/link", "new/link")

	entry, ok := c.items["new/link"]
	if !ok {
		t.Fatal("renamed dirty entry missing from cache")
	}
	if !entry.dirty {
		t.Fatal("renamed dirty entry lost dirty state")
	}
	if !entry.item.MetaKnown {
		t.Fatal("renamed dirty entry lost MetaKnown")
	}
	if entry.item.Meta.Type != "symlink" || entry.item.Meta.Target != "hello.txt" {
		t.Fatalf("renamed dirty metadata = %#v, want preserved symlink metadata", entry.item.Meta)
	}
}

func TestCacheRenameCleanEntryHydratesOnlyOnce(t *testing.T) {
	c, hits := newGraphFetchTestClient(t)
	c.items["old/name"] = itemCacheEntry{
		item: DavItem{
			Path:      "old/name",
			Name:      "name",
			MetaKnown: false,
		},
		dirty: false,
	}

	c.cacheRename("old/name", "new/renamed")
	if err := simulateGetMetaFetches(c, "new/renamed", 3); err != nil {
		t.Fatal(err)
	}

	if got := hits.Load(); got != 1 {
		t.Fatalf("Graph fetch count = %d, want 1 after clean rename hydration", got)
	}
}

func TestDirtyIncompleteEntryRefetchesEveryTime(t *testing.T) {
	c, hits := newGraphFetchTestClient(t)
	c.items["new/renamed"] = itemCacheEntry{
		item: DavItem{
			Path:      "new/renamed",
			Name:      "renamed",
			MetaKnown: false,
		},
		dirty: true,
	}

	if err := simulateGetMetaFetches(c, "new/renamed", 3); err != nil {
		t.Fatal(err)
	}

	if got := hits.Load(); got != 3 {
		t.Fatalf("Graph fetch count = %d, want 3 for dirty incomplete entry", got)
	}
}

func TestDirtyLocalMetadataSkipsGraphFetch(t *testing.T) {
	c, hits := newGraphFetchTestClient(t)
	c.cacheSetDirty("dir/link", DavItem{
		Path: "dir/link",
		Name: "link",
		Meta: Meta{Type: "symlink", Target: "hello.txt"},
	})

	if err := simulateGetMetaFetches(c, "dir/link", 3); err != nil {
		t.Fatal(err)
	}

	if got := hits.Load(); got != 0 {
		t.Fatalf("Graph fetch count = %d, want 0 for dirty local metadata", got)
	}
}

func BenchmarkRenameMetadataHydration(b *testing.B) {
	b.Run("clean_rename_fixed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			c, _ := newGraphFetchTestClient(b)
			c.items["old/name"] = itemCacheEntry{
				item: DavItem{
					Path:      "old/name",
					Name:      "name",
					MetaKnown: false,
				},
				dirty: false,
			}
			c.cacheRename("old/name", "new/renamed")
			if err := simulateGetMetaFetches(c, "new/renamed", 10); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("dirty_incomplete_baseline", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			c, _ := newGraphFetchTestClient(b)
			c.items["new/renamed"] = itemCacheEntry{
				item: DavItem{
					Path:      "new/renamed",
					Name:      "renamed",
					MetaKnown: false,
				},
				dirty: true,
			}
			if err := simulateGetMetaFetches(c, "new/renamed", 10); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkDirtyLocalMetadataRead(b *testing.B) {
	b.Run("fixed_dirty_local_cache", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			c, _ := newGraphFetchTestClient(b)
			c.cacheSetDirty("dir/link", DavItem{
				Path: "dir/link",
				Name: "link",
				Meta: Meta{Type: "symlink", Target: "hello.txt"},
			})
			if err := simulateGetMetaFetches(c, "dir/link", 10); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("baseline_dirty_without_metaknown", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			c, _ := newGraphFetchTestClient(b)
			c.items["dir/link"] = itemCacheEntry{
				item: DavItem{
					Path:      "dir/link",
					Name:      "link",
					MetaKnown: false,
					Meta:      Meta{Type: "symlink", Target: "hello.txt"},
				},
				dirty: true,
			}
			if err := simulateGetMetaFetches(c, "dir/link", 10); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func simulateGetMetaFetches(c *Client, davPath string, n int) error {
	for i := 0; i < n; i++ {
		item, ok := c.cacheGet(davPath)
		if ok && item.MetaKnown {
			continue
		}
		if _, err := c.propfindSingle(davPath, Meta{}); err != nil {
			return err
		}
	}
	return nil
}

func newGraphFetchTestClient(tb testing.TB) (*Client, *atomic.Int64) {
	tb.Helper()

	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		name := "renamed"
		if parts := strings.Split(r.URL.Path, "/"); len(parts) > 0 {
			last := parts[len(parts)-1]
			last = strings.TrimSuffix(last, ":")
			if last != "" && !strings.Contains(last, "root") {
				if decoded, err := url.PathUnescape(last); err == nil {
					name = decoded
				}
			}
		}
		_ = json.NewEncoder(w).Encode(graphItem{
			Name: name,
			ETag: `"etag"`,
		})
	}))
	tb.Cleanup(server.Close)

	targetURL, err := url.Parse(server.URL)
	if err != nil {
		tb.Fatal(err)
	}
	baseTransport := server.Client().Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}

	c := &Client{
		driveID:      "drive",
		configFile:   "/nonexistent",
		remote:       "unused",
		token:        "token",
		httpClient:   &http.Client{Transport: rewriteTransport{base: baseTransport, target: targetURL}},
		dirCacheTime: 0,
		items:        make(map[string]itemCacheEntry),
		dirs:         make(map[string]dirCacheEntry),
	}
	return c, &hits
}

type rewriteTransport struct {
	base   http.RoundTripper
	target *url.URL
}

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	urlCopy := *clone.URL
	urlCopy.Scheme = rt.target.Scheme
	urlCopy.Host = rt.target.Host
	clone.URL = &urlCopy
	if clone.GetBody == nil && clone.Body != nil && clone.Body != http.NoBody {
		bodyBytes, err := io.ReadAll(clone.Body)
		if err != nil {
			return nil, err
		}
		_ = clone.Body.Close()
		clone.Body = io.NopCloser(strings.NewReader(string(bodyBytes)))
		clone.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(string(bodyBytes))), nil
		}
		req.Body = io.NopCloser(strings.NewReader(string(bodyBytes)))
	}
	return rt.base.RoundTrip(clone)
}
