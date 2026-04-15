package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// itemCacheEntry wraps a cached DavItem with TTL and dirty tracking.
type itemCacheEntry struct {
	item    DavItem
	expires time.Time
	dirty   bool // set by local ops; prevents network data from overwriting
}

// dirCacheEntry caches a directory listing.
type dirCacheEntry struct {
	items   []DavItem
	expires time.Time
}

// Client is the MS Graph API metadata client for posixfs.
// It keeps the same type name and method signatures as the old WebDAV client
// so overlay.go requires zero changes.
type Client struct {
	driveID    string
	configFile string // path to rclone.conf for access_token extraction
	remote     string // remote name in rclone.conf (e.g. "onedrive")

	tokenMu    sync.RWMutex
	token      string
	tokenMtime time.Time

	httpClient   *http.Client
	dirCacheTime time.Duration

	cacheMu sync.RWMutex
	items   map[string]itemCacheEntry
	dirs    map[string]dirCacheEntry

	// delta sync — stores the @odata.deltaLink URL from the last full/incremental sync.
	deltaTokenMu sync.RWMutex
	deltaToken   string // full deltaLink URL; empty = no token yet
}

// NewClient creates a Graph API client for the given drive.
func NewClient(driveID, configFile, remote string, dirCacheTime time.Duration) *Client {
	c := &Client{
		driveID:      driveID,
		configFile:   configFile,
		remote:       remote,
		dirCacheTime: dirCacheTime,
		httpClient:   &http.Client{Timeout: 60 * time.Second},
		items:        make(map[string]itemCacheEntry),
		dirs:         make(map[string]dirCacheEntry),
	}
	// Load initial token (best-effort; individual API calls will retry on 401)
	if tok, err := readAccessToken(configFile, remote); err == nil {
		c.token = tok
		if fi, err := os.Stat(configFile); err == nil {
			c.tokenMtime = fi.ModTime()
		}
	}
	return c
}

// RefreshToken forces a re-read of the access token from rclone.conf.
// Called externally when the config file mtime changes.
func (c *Client) RefreshToken() {
	tok, err := readAccessToken(c.configFile, c.remote)
	if err != nil {
		return
	}
	c.tokenMu.Lock()
	c.token = tok
	if fi, err := os.Stat(c.configFile); err == nil {
		c.tokenMtime = fi.ModTime()
	}
	c.tokenMu.Unlock()
}

// refreshTokenIfNeeded re-reads rclone.conf when its mtime has advanced.
// Called automatically before each HTTP request.
func (c *Client) refreshTokenIfNeeded() {
	fi, err := os.Stat(c.configFile)
	if err != nil {
		return
	}
	c.tokenMu.RLock()
	mtime := c.tokenMtime
	c.tokenMu.RUnlock()
	if !fi.ModTime().After(mtime) {
		return
	}
	tok, err := readAccessToken(c.configFile, c.remote)
	if err != nil {
		return
	}
	c.tokenMu.Lock()
	c.token = tok
	c.tokenMtime = fi.ModTime()
	c.tokenMu.Unlock()
}

// ── Cache helpers ─────────────────────────────────────────────────────────────

func (c *Client) cacheExpiry() time.Time {
	if c.dirCacheTime > 0 {
		return time.Now().Add(c.dirCacheTime)
	}
	return time.Now().Add(365 * 24 * time.Hour) // effectively forever
}

func (c *Client) cacheGet(davPath string) (DavItem, bool) {
	c.cacheMu.RLock()
	e, ok := c.items[davPath]
	c.cacheMu.RUnlock()
	if !ok || time.Now().After(e.expires) {
		return DavItem{}, false
	}
	return e.item, true
}

func (c *Client) cacheSet(davPath string, item DavItem) {
	c.cacheMu.Lock()
	c.items[davPath] = itemCacheEntry{item: item, expires: c.cacheExpiry()}
	c.cacheMu.Unlock()
}

// cacheSetDirty stores a locally-modified entry that network fetches must not overwrite.
func (c *Client) cacheSetDirty(davPath string, item DavItem) {
	item.MetaKnown = true
	c.cacheMu.Lock()
	c.items[davPath] = itemCacheEntry{item: item, expires: c.cacheExpiry(), dirty: true}
	c.cacheMu.Unlock()
}

// cacheSetFromNetwork stores a network-fetched entry, skipping dirty entries.
func (c *Client) cacheSetFromNetwork(davPath string, item DavItem) {
	c.cacheMu.Lock()
	if e, ok := c.items[davPath]; ok && e.dirty {
		c.cacheMu.Unlock()
		return
	}
	c.items[davPath] = itemCacheEntry{item: item, expires: c.cacheExpiry()}
	c.cacheMu.Unlock()
}

// cacheClearDirty removes the dirty flag after a successful Proppatch.
func (c *Client) cacheClearDirty(davPath string) {
	c.cacheMu.Lock()
	if e, ok := c.items[davPath]; ok {
		e.dirty = false
		c.items[davPath] = e
	}
	c.cacheMu.Unlock()
}

func (c *Client) cacheInvalidate(davPath string) {
	c.cacheMu.Lock()
	if e, ok := c.items[davPath]; !ok || !e.dirty {
		delete(c.items, davPath)
	}
	c.cacheMu.Unlock()
}

func (c *Client) dirCacheGet(davPath string) ([]DavItem, bool) {
	c.cacheMu.RLock()
	e, ok := c.dirs[davPath]
	c.cacheMu.RUnlock()
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	return e.items, true
}

func (c *Client) dirCacheSet(davPath string, items []DavItem) {
	c.cacheMu.Lock()
	c.dirs[davPath] = dirCacheEntry{items: items, expires: c.cacheExpiry()}
	c.cacheMu.Unlock()
}

// dirCacheKeys returns a snapshot of all cached directory davPaths.
func (c *Client) dirCacheKeys() []string {
	c.cacheMu.RLock()
	keys := make([]string, 0, len(c.dirs))
	for k := range c.dirs {
		keys = append(keys, k)
	}
	c.cacheMu.RUnlock()
	return keys
}

// cacheRename migrates a cached item from oldPath to newPath.
// Called by Rename() so the new path gets an immediate cache hit instead of a
// network round-trip, and the old path entry is removed to prevent stale reads.
func (c *Client) cacheRename(oldPath, newPath string) {
	c.cacheMu.Lock()
	if e, ok := c.items[oldPath]; ok {
		item := e.item
		item.Path = newPath
		item.Name = newPath[strings.LastIndex(newPath, "/")+1:]
		c.items[newPath] = itemCacheEntry{item: item, expires: e.expires, dirty: e.dirty}
		delete(c.items, oldPath)
	}
	c.cacheMu.Unlock()
}

// cacheInvalidateDir evicts a directory listing and its parent's listing.
func (c *Client) cacheInvalidateDir(davPath string) {
	parent := parentDavPath(davPath)
	c.cacheMu.Lock()
	delete(c.dirs, davPath)
	delete(c.dirs, parent)
	c.cacheMu.Unlock()
}

// dirCacheRemoveEntry surgically removes a single child from a parent's cached
// directory listing WITHOUT nuking the entire cache entry.  This keeps the
// remaining entries warm so subsequent Readdirs on the same parent are still
// cache hits.  Used by Unlink/Rmdir instead of cacheInvalidateDir.
func (c *Client) dirCacheRemoveEntry(parentDP, childDP string) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	e, ok := c.dirs[parentDP]
	if !ok {
		return
	}
	filtered := make([]DavItem, 0, len(e.items))
	for _, item := range e.items {
		if item.Path != childDP {
			filtered = append(filtered, item)
		}
	}
	c.dirs[parentDP] = dirCacheEntry{items: filtered, expires: e.expires}
}

// dirCacheEvict removes a directory's own cached listing (but not its parent's).
// Used after Rmdir to discard the removed dir's stale listing.
func (c *Client) dirCacheEvict(davPath string) {
	c.cacheMu.Lock()
	delete(c.dirs, davPath)
	c.cacheMu.Unlock()
}

func parentDavPath(davPath string) string {
	if davPath == "" {
		return ""
	}
	idx := strings.LastIndex(davPath, "/")
	if idx < 0 {
		return ""
	}
	return davPath[:idx]
}

// ── Graph API types ───────────────────────────────────────────────────────────

// graphItem is the JSON structure for a MS Graph API drive item.
type graphItem struct {
	Name                 string          `json:"name"`
	Size                 int64           `json:"size"`
	Description          string          `json:"description"`
	File                 json.RawMessage `json:"file"`
	Folder               json.RawMessage `json:"folder"`
	LastModifiedDateTime string          `json:"lastModifiedDateTime"`
	CreatedDateTime      string          `json:"createdDateTime"`
	ETag                 string          `json:"eTag"`
	ID                   string          `json:"id"`
}

// DavItem holds the metadata for a single filesystem item.
// The name "DavItem" is kept for overlay.go compatibility.
type DavItem struct {
	Path  string
	Name  string
	IsDir bool
	Size  int64
	MTime time.Time
	CTime time.Time
	ETag  string
	Meta  Meta
	// MetaKnown reports whether POSIX metadata was fetched from an endpoint that
	// actually returns the description field reliably. Delta responses on
	// OneDrive often omit description even when it exists, so callers must fall
	// back to a direct item fetch before trusting Meta for attrs/symlink type.
	MetaKnown bool
}

// graphItemToDavItem converts a Graph API item to a DavItem.
func graphItemToDavItem(gi graphItem, davPath string, defaultMeta Meta) DavItem {
	item := DavItem{
		Path:  davPath,
		Name:  gi.Name,
		IsDir: gi.Folder != nil,
		Size:  gi.Size,
		ETag:  strings.Trim(gi.ETag, `"`),
	}
	if t, err := time.Parse(time.RFC3339, gi.LastModifiedDateTime); err == nil {
		item.MTime = t
	}
	if t, err := time.Parse(time.RFC3339, gi.CreatedDateTime); err == nil {
		item.CTime = t
	}
	meta := defaultMeta
	if gi.Description != "" && strings.Contains(gi.Description, "[webdav]") {
		parsed := parseDescription(gi.Description)
		meta.Mode = parsed.Mode
		meta.Type = parsed.Type
		meta.Target = parsed.Target
		if parsed.UID != 0 && parsed.UID != 65534 {
			meta.UID = parsed.UID
		}
		if parsed.GID != 0 && parsed.GID != 65534 {
			meta.GID = parsed.GID
		}
	}
	item.Meta = meta
	return item
}

// ── HTTP helpers ──────────────────────────────────────────────────────────────

// graphItemURL builds the MS Graph item URL for the given drive-relative path.
// davPath is posixfs-relative: "" = drive root, "foo" = /foo, "foo/bar" = /foo/bar.
//
//	root:        GET /drives/{id}/root
//	non-root:    GET /drives/{id}/root:/{encoded-path}:
func (c *Client) graphItemURL(davPath string) string {
	base := "https://graph.microsoft.com/v1.0/drives/" + c.driveID
	if davPath == "" {
		return base + "/root"
	}
	segments := strings.Split(davPath, "/")
	encoded := make([]string, len(segments))
	for i, seg := range segments {
		encoded[i] = url.PathEscape(seg)
	}
	return base + "/root:/" + strings.Join(encoded, "/") + ":"
}

const graphSelect = "?$select=name,size,description,file,folder,lastModifiedDateTime,createdDateTime,eTag,id"

// do executes an authenticated Graph API request.
func (c *Client) do(req *http.Request) (*http.Response, error) {
	c.refreshTokenIfNeeded()
	c.tokenMu.RLock()
	tok := c.token
	c.tokenMu.RUnlock()
	req.Header.Set("Authorization", "Bearer "+tok)
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.httpClient.Do(req)
}

// ── Propfind ──────────────────────────────────────────────────────────────────

// Propfind retrieves item metadata (depth=0) or directory listing (depth=1).
// Signature is identical to the old WebDAV client for overlay.go compatibility.
func (c *Client) Propfind(path string, depth int, defaultMeta Meta) ([]DavItem, error) {
	if depth == 0 {
		if item, ok := c.cacheGet(path); ok {
			return []DavItem{item}, nil
		}
		return c.propfindSingle(path, defaultMeta)
	}
	if items, ok := c.dirCacheGet(path); ok {
		return items, nil
	}
	return c.propfindChildren(path, defaultMeta)
}

// propfindSingle fetches metadata for a single item.
func (c *Client) propfindSingle(davPath string, defaultMeta Meta) ([]DavItem, error) {
	apiURL := c.graphItemURL(davPath) + graphSelect
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := checkGraphStatus(resp); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var gi graphItem
	if err := json.Unmarshal(body, &gi); err != nil {
		return nil, fmt.Errorf("parse Graph item response: %w", err)
	}
	item := graphItemToDavItem(gi, davPath, defaultMeta)
	item.MetaKnown = true
	c.cacheSetFromNetwork(davPath, item)
	return []DavItem{item}, nil
}

// propfindChildren lists a directory's children (with pagination).
func (c *Client) propfindChildren(davPath string, defaultMeta Meta) ([]DavItem, error) {
	// Children URL: root/children or root:/{path}:/children
	apiURL := c.graphItemURL(davPath) + "/children" + graphSelect + "&$top=1000"

	var allItems []DavItem
	for apiURL != "" {
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.do(req)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if err := checkGraphStatus(resp); err != nil {
			return nil, err
		}

		var page struct {
			Value    []graphItem `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("parse Graph children response: %w", err)
		}

		for _, gi := range page.Value {
			childPath := davPath
			if childPath != "" {
				childPath += "/"
			}
			childPath += gi.Name
			item := graphItemToDavItem(gi, childPath, defaultMeta)
			item.MetaKnown = true
			allItems = append(allItems, item)
			c.cacheSetFromNetwork(childPath, item)
		}
		apiURL = page.NextLink // empty on last page
	}

	c.dirCacheSet(davPath, allItems)
	return allItems, nil
}

// ── Proppatch ─────────────────────────────────────────────────────────────────

// Proppatch stores POSIX metadata by writing the item's OneDrive description field.
// Props keys: "uid", "gid", "mode" (octal string), "type", "target".
// Signature is identical to the old WebDAV client for overlay.go compatibility.
func (c *Client) Proppatch(path string, props map[string]string) error {
	// overlay.go always calls cacheSetDirty before asyncProppatch, so the cache
	// already holds the merged meta. Use it to build the full description string.
	meta := Meta{}
	if item, ok := c.cacheGet(path); ok {
		meta = item.Meta
	} else {
		// Fallback: rebuild from props (cache may have been evicted in rare cases)
		meta = propsToMeta(props)
	}

	description := buildDescription(meta)
	payload, err := json.Marshal(map[string]string{"description": description})
	if err != nil {
		return err
	}

	req, err := http.NewRequest("PATCH", c.graphItemURL(path), strings.NewReader(string(payload)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return checkGraphStatus(resp)
}

// BatchProppatchResult holds the outcome of a single item in a batch PATCH.
type BatchProppatchResult struct {
	DavPath string
	Err     error // nil = success, non-nil = failed (caller decides retry)
}

// BatchProppatch issues up to 20 PATCH requests in a single Graph API $batch
// call. Returns one result per input path (same order) and a non-zero
// duration if OneDrive returned 429 and the caller should pause before retrying.
func (c *Client) BatchProppatch(paths []string) ([]BatchProppatchResult, time.Duration) {
	results := make([]BatchProppatchResult, len(paths))
	for i, p := range paths {
		results[i].DavPath = p
	}
	if len(paths) == 0 {
		return results, 0
	}

	// Build $batch request body.
	type batchRequest struct {
		ID      string            `json:"id"`
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    map[string]string `json:"body"`
	}
	type batchEnvelope struct {
		Requests []batchRequest `json:"requests"`
	}

	reqs := make([]batchRequest, len(paths))
	for i, davPath := range paths {
		// Build description from cache.
		meta := Meta{}
		if item, ok := c.cacheGet(davPath); ok {
			meta = item.Meta
		}
		desc := buildDescription(meta)

		// Batch subrequest URLs are relative to the versioned base URL
		// (https://graph.microsoft.com/v1.0) — do NOT include "/v1.0/" prefix.
		var itemPath string
		if davPath == "" {
			itemPath = "/drives/" + c.driveID + "/root"
		} else {
			segments := strings.Split(davPath, "/")
			encoded := make([]string, len(segments))
			for j, seg := range segments {
				encoded[j] = url.PathEscape(seg)
			}
			itemPath = "/drives/" + c.driveID + "/root:/" + strings.Join(encoded, "/") + ":"
		}

		reqs[i] = batchRequest{
			ID:     fmt.Sprintf("%d", i),
			Method: "PATCH",
			URL:    itemPath,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
			Body: map[string]string{"description": desc},
		}
	}

	payload, err := json.Marshal(batchEnvelope{Requests: reqs})
	if err != nil {
		for i := range results {
			results[i].Err = err
		}
		return results, 0
	}

	req, err := http.NewRequest("POST",
		"https://graph.microsoft.com/v1.0/$batch",
		strings.NewReader(string(payload)))
	if err != nil {
		for i := range results {
			results[i].Err = err
		}
		return results, 0
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.do(req)
	if err != nil {
		for i := range results {
			results[i].Err = err
		}
		return results, 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		for i := range results {
			results[i].Err = err
		}
		return results, 0
	}

	// 429 on the outer $batch call — OneDrive is rate-limiting us.
	// Respect the Retry-After header and signal the flush worker to pause.
	if resp.StatusCode == http.StatusTooManyRequests {
		backoff := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		log.Printf("[posixfs graph] $batch 429 rate limited, backing off %s", backoff)
		for i := range results {
			results[i].Err = fmt.Errorf("HTTP 429")
		}
		return results, backoff
	}

	if err := checkGraphStatus(resp); err != nil {
		log.Printf("[posixfs graph] $batch outer error %d: %s", resp.StatusCode, string(body))
		for i := range results {
			results[i].Err = err
		}
		return results, 0
	}

	// Parse individual response statuses.
	type batchResponse struct {
		ID     string          `json:"id"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	var envelope struct {
		Responses []batchResponse `json:"responses"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		for i := range results {
			results[i].Err = fmt.Errorf("parse $batch response: %w", err)
		}
		return results, 0
	}
	// Map response ID (string index) back to result slot.
	for _, br := range envelope.Responses {
		var idx int
		fmt.Sscanf(br.ID, "%d", &idx)
		if idx >= 0 && idx < len(results) {
			if br.Status >= 200 && br.Status < 300 {
				results[idx].Err = nil
			} else {
				// 400 "invalidRequest: Either 'folder' or 'file' must be provided"
				// happens in $batch when the target path doesn't exist yet on OneDrive
				// (e.g. file still in rclone write-back buffer — flush fires 200ms after
				// the write but write-back uploads 2s later). Map to EAGAIN so the flush
				// worker retries on the next cycle (≤30s), by which time the file is
				// guaranteed to be on OneDrive.
				if br.Status == http.StatusBadRequest && isBatchCreateError(br.Body) {
					results[idx].Err = syscall.EAGAIN
				} else {
					if br.Status != http.StatusNotFound {
						log.Printf("[posixfs graph] PROPPATCH %q status=%d body=%s",
							results[idx].DavPath, br.Status, br.Body)
					}
					results[idx].Err = httpStatusToError(br.Status)
				}
			}
		}
	}
	return results, 0
}

// isBatchCreateError returns true when a $batch 400 body contains the
// "folder or file required" message, indicating the item doesn't exist yet.
func isBatchCreateError(body json.RawMessage) bool {
	var resp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &resp) == nil && resp.Error.Code == "invalidRequest"
}

// parseRetryAfterHeader parses the Retry-After header value (seconds integer).
// Falls back to 60s if the header is absent or unparseable.
func parseRetryAfterHeader(h string) time.Duration {
	if h != "" {
		if secs, err := strconv.Atoi(h); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 60 * time.Second
}

// propsToMeta converts a props map to a Meta struct (fallback for Proppatch).
func propsToMeta(props map[string]string) Meta {
	var m Meta
	if v, ok := props["uid"]; ok {
		fmt.Sscanf(v, "%d", &m.UID)
	}
	if v, ok := props["gid"]; ok {
		fmt.Sscanf(v, "%d", &m.GID)
	}
	if v, ok := props["mode"]; ok {
		fmt.Sscanf(v, "%o", &m.Mode)
	}
	if v, ok := props["type"]; ok {
		m.Type = v
	}
	if v, ok := props["target"]; ok {
		m.Target = v
	}
	return m
}

// ── DeleteItem ────────────────────────────────────────────────────────────────

// DeleteItem deletes a file or directory (and all its contents) via a single
// Graph API call. This is the equivalent of rclone's Purge — one DELETE request
// regardless of how many files are inside the directory.
func (c *Client) DeleteItem(davPath string) error {
	req, err := http.NewRequest("DELETE", c.graphItemURL(davPath), nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return nil // already gone — treat as success
	}
	return checkGraphStatus(resp)
}

// CreateFolder creates a directory at davPath via the Graph API, bypassing
// rclone's VFS entirely. This avoids the OneDrive recycle-bin restore problem
// where a delete+recreate at the same path returns the old (recycled) item ID.
//
// conflictBehavior: "fail"   → returns an error if the path already exists (409)
// conflictBehavior: "rename" → creates "name 1" if "name" exists
//
// The parent davPath and the directory name are derived by splitting davPath on
// the last "/" separator.
func (c *Client) CreateFolder(davPath string) error {
	parentDP, name := splitParentName(davPath)
	// POST /drives/{id}/root:/parent:/children  (or /drives/{id}/root/children for root)
	var parentURL string
	if parentDP == "" {
		parentURL = "https://graph.microsoft.com/v1.0/drives/" + c.driveID + "/root/children"
	} else {
		segments := strings.Split(parentDP, "/")
		encoded := make([]string, len(segments))
		for i, seg := range segments {
			encoded[i] = url.PathEscape(seg)
		}
		parentURL = "https://graph.microsoft.com/v1.0/drives/" + c.driveID +
			"/root:/" + strings.Join(encoded, "/") + ":/children"
	}

	body, _ := json.Marshal(map[string]interface{}{
		"name":                              name,
		"folder":                            map[string]interface{}{},
		"@microsoft.graph.conflictBehavior": "fail",
	})
	req, err := http.NewRequest("POST", parentURL, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == http.StatusCreated {
		return nil
	}
	if resp.StatusCode == http.StatusConflict {
		return os.ErrExist // 409 = item already exists at this path
	}
	return checkGraphStatus(resp)
}

// splitParentName splits a dav path like "ProjectY/myvenv" into ("ProjectY", "myvenv").
// For top-level names like "myvenv", returns ("", "myvenv").
func splitParentName(davPath string) (parent, name string) {
	i := strings.LastIndex(davPath, "/")
	if i < 0 {
		return "", davPath
	}
	return davPath[:i], davPath[i+1:]
}

// BatchDelete issues up to 20 DELETE requests in a single Graph API $batch call.
// 204 = success, 404 = already gone (treated as success).
// Returns one error per input path (nil = success).
func (c *Client) BatchDelete(davPaths []string) []error {
	results := make([]error, len(davPaths))
	if len(davPaths) == 0 {
		return results
	}

	type batchRequest struct {
		ID     string `json:"id"`
		Method string `json:"method"`
		URL    string `json:"url"`
	}
	type batchEnvelope struct {
		Requests []batchRequest `json:"requests"`
	}

	reqs := make([]batchRequest, len(davPaths))
	for i, davPath := range davPaths {
		var itemPath string
		if davPath == "" {
			itemPath = "/drives/" + c.driveID + "/root"
		} else {
			segments := strings.Split(davPath, "/")
			encoded := make([]string, len(segments))
			for j, seg := range segments {
				encoded[j] = url.PathEscape(seg)
			}
			itemPath = "/drives/" + c.driveID + "/root:/" + strings.Join(encoded, "/") + ":"
		}
		reqs[i] = batchRequest{ID: fmt.Sprintf("%d", i), Method: "DELETE", URL: itemPath}
	}

	payload, err := json.Marshal(batchEnvelope{Requests: reqs})
	if err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}

	req, err := http.NewRequest("POST", "https://graph.microsoft.com/v1.0/$batch", strings.NewReader(string(payload)))
	if err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.do(req)
	if err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}
	if err := checkGraphStatus(resp); err != nil {
		for i := range results {
			results[i] = err
		}
		return results
	}

	type batchResponse struct {
		ID     string `json:"id"`
		Status int    `json:"status"`
	}
	var envelope struct {
		Responses []batchResponse `json:"responses"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		for i := range results {
			results[i] = fmt.Errorf("parse $batch delete response: %w", err)
		}
		return results
	}
	for _, br := range envelope.Responses {
		var idx int
		fmt.Sscanf(br.ID, "%d", &idx)
		if idx >= 0 && idx < len(results) {
			if br.Status == 204 || br.Status == 404 {
				results[idx] = nil // success or already gone
			} else {
				results[idx] = httpStatusToError(br.Status)
			}
		}
	}
	return results
}

// ── Status check ──────────────────────────────────────────────────────────────

func checkGraphStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return httpStatusToError(resp.StatusCode)
}

// ── Token helpers ─────────────────────────────────────────────────────────────

// ── Delta sync ────────────────────────────────────────────────────────────────

// parentRef is the parentReference field returned by Graph API delta queries.
type parentRef struct {
	DriveID string `json:"driveId"`
	Path    string `json:"path"` // "/drives/{id}/root" or "/drives/{id}/root:/path/to/parent"
}

// graphDeltaItem extends graphItem with the parent path and deletion marker
// present in delta query responses.
type graphDeltaItem struct {
	graphItem
	ParentRef *parentRef       `json:"parentReference"`
	Deleted   *json.RawMessage `json:"deleted"` // non-nil = item was deleted
}

// graphDeltaPage is the JSON envelope for a delta query page.
type graphDeltaPage struct {
	Value     []graphDeltaItem `json:"value"`
	NextLink  string           `json:"@odata.nextLink"`  // present while more pages remain
	DeltaLink string           `json:"@odata.deltaLink"` // present on the last page only
}

// graphDeltaURL returns the initial delta query URL for a full drive scan.
func (c *Client) graphDeltaURL() string {
	return "https://graph.microsoft.com/v1.0/drives/" + c.driveID +
		"/root/delta?$select=name,size,description,file,folder," +
		"lastModifiedDateTime,createdDateTime,eTag,id,parentReference"
}

// rootRelPath extracts the posixfs-relative path from a parentReference.path.
// Graph API format: "/drives/{driveId}/root" (root) or "/drives/{driveId}/root:/path".
// The driveId in the path may differ in casing or encoding from c.driveID, so
// we locate the "/root" sentinel rather than matching c.driveID literally.
// Returns ("", false) for paths that don't contain a "/root" marker (e.g. the
// drive root item itself whose parent has no "/root" in the path).
func rootRelPath(parentPath string) (string, bool) {
	// Find "/root" followed by end-of-string, ":", or "/" (not an arbitrary substring).
	idx := strings.Index(parentPath, "/root")
	if idx < 0 {
		return "", false
	}
	after := parentPath[idx+5:] // skip "/root"
	// Valid suffixes: "" (root itself), ":" (root with colon), ":/" (root + path)
	if after != "" && !strings.HasPrefix(after, ":") {
		return "", false // "/root" appears as part of something else — skip
	}
	rest := strings.TrimPrefix(after, ":")
	rest = strings.TrimPrefix(rest, "/")
	return rest, true // rest="" = drive root; "foo/bar" = that subdirectory
}

// davPathFromDelta returns the posixfs-relative path for a delta item and
// whether the item belongs to this drive's namespace (false = skip it).
func (c *Client) davPathFromDelta(gi graphDeltaItem) (davPath string, ok bool) {
	if gi.ParentRef == nil || gi.Name == "" {
		return "", false
	}
	parentRel, ok := rootRelPath(gi.ParentRef.Path)
	if !ok {
		return "", false
	}
	if parentRel == "" {
		return gi.Name, true
	}
	return parentRel + "/" + gi.Name, true
}

// parentDavPathFromRef extracts the parent's posixfs-relative path from a parentReference.
func (c *Client) parentDavPathFromRef(ref *parentRef) (string, bool) {
	if ref == nil {
		return "", false
	}
	return rootRelPath(ref.Path)
}

// fetchDeltaPages fetches all pages starting from apiURL, calling fn for each
// page. Returns the final deltaLink token (empty if not reached).
func (c *Client) fetchDeltaPages(ctx context.Context, apiURL string, fn func([]graphDeltaItem)) (deltaLink string, err error) {
	for apiURL != "" {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}

		req, err := http.NewRequestWithContext(ctx, "GET", apiURL, nil)
		if err != nil {
			return "", err
		}
		resp, err := c.do(req)
		if err != nil {
			return "", err
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		if err := checkGraphStatus(resp); err != nil {
			return "", err
		}

		var page graphDeltaPage
		if err := json.Unmarshal(body, &page); err != nil {
			return "", fmt.Errorf("parse delta page: %w", err)
		}
		fn(page.Value)
		if page.DeltaLink != "" {
			deltaLink = page.DeltaLink
		}
		apiURL = page.NextLink
	}
	return deltaLink, nil
}

// WarmCache fetches all drive items via the Graph API delta endpoint and
// populates both the item cache and the directory listing cache.
// This is typically called once per mount in a background goroutine.
func (c *Client) WarmCache(ctx context.Context, defMeta Meta) error {
	// byParent accumulates children grouped by parent davPath for dir cache.
	// Inner map keyed by child davPath to deduplicate: Graph delta may return
	// the same item multiple times (e.g. after repeated creates/renames),
	// and only the last occurrence should be kept.
	byParent := make(map[string]map[string]DavItem)
	total := 0

	deltaLink, err := c.fetchDeltaPages(ctx, c.graphDeltaURL(), func(items []graphDeltaItem) {
		for _, gi := range items {
			if gi.Deleted != nil || gi.Name == "" {
				continue
			}
			davPath, ok := c.davPathFromDelta(gi)
			if !ok {
				continue
			}
			item := graphItemToDavItem(gi.graphItem, davPath, defMeta)
			item.MetaKnown = false
			c.cacheSetFromNetwork(davPath, item)

			parentDP, ok := c.parentDavPathFromRef(gi.ParentRef)
			if ok {
				if byParent[parentDP] == nil {
					byParent[parentDP] = make(map[string]DavItem)
				}
				byParent[parentDP][davPath] = item
			}
			// Pre-create an empty dir entry for directory items so that
			// empty directories are also in the cache (no children = no key otherwise).
			if item.IsDir {
				if byParent[davPath] == nil {
					byParent[davPath] = make(map[string]DavItem)
				}
			}
			total++
		}
	})
	if err != nil {
		return err
	}

	// Populate dir cache for every parent directory discovered.
	c.cacheMu.Lock()
	for parentDP, childMap := range byParent {
		children := make([]DavItem, 0, len(childMap))
		for _, item := range childMap {
			children = append(children, item)
		}
		c.dirs[parentDP] = dirCacheEntry{items: children, expires: c.cacheExpiry()}
	}
	c.cacheMu.Unlock()

	// Save delta token for incremental polling.
	if deltaLink != "" {
		c.deltaTokenMu.Lock()
		c.deltaToken = deltaLink
		c.deltaTokenMu.Unlock()
	}

	log.Printf("[posixfs graph] warm cache complete: %d items, %d dirs", total, len(byParent))
	return nil
}

// PollDelta fetches only items changed since the last WarmCache or PollDelta call
// and applies them to the cache. Falls back to a full WarmCache on HTTP 410 Gone
// (expired token).
func (c *Client) PollDelta(ctx context.Context, defMeta Meta) error {
	c.deltaTokenMu.RLock()
	token := c.deltaToken
	c.deltaTokenMu.RUnlock()

	if token == "" {
		return c.WarmCache(ctx, defMeta)
	}

	// Check for token expiry before sending.
	req, err := http.NewRequestWithContext(ctx, "GET", token, nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	// 410 Gone = delta token expired; fall back to full re-sync.
	if resp.StatusCode == http.StatusGone {
		resp.Body.Close()
		c.deltaTokenMu.Lock()
		c.deltaToken = ""
		c.deltaTokenMu.Unlock()
		return c.WarmCache(ctx, defMeta)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if err := checkGraphStatus(resp); err != nil {
		return err
	}

	var firstPage graphDeltaPage
	if err := json.Unmarshal(body, &firstPage); err != nil {
		return fmt.Errorf("parse delta poll response: %w", err)
	}

	// Process first page + any further pages.
	affectedParents := make(map[string]struct{})
	changed := 0

	applyItems := func(items []graphDeltaItem) {
		for _, gi := range items {
			if gi.Name == "" {
				continue
			}
			davPath, ok := c.davPathFromDelta(gi)
			if !ok {
				continue
			}
			parentDP, _ := c.parentDavPathFromRef(gi.ParentRef)
			if gi.Deleted != nil {
				c.cacheInvalidate(davPath)
			} else {
				item := graphItemToDavItem(gi.graphItem, davPath, defMeta)
				item.MetaKnown = false
				c.cacheSetFromNetwork(davPath, item)
			}
			affectedParents[parentDP] = struct{}{}
			changed++
		}
	}

	applyItems(firstPage.Value)

	// If there are more pages, fetch them.
	if firstPage.NextLink != "" {
		deltaLink, err := c.fetchDeltaPages(ctx, firstPage.NextLink, applyItems)
		if err != nil {
			return err
		}
		if deltaLink != "" {
			c.deltaTokenMu.Lock()
			c.deltaToken = deltaLink
			c.deltaTokenMu.Unlock()
		}
	} else if firstPage.DeltaLink != "" {
		c.deltaTokenMu.Lock()
		c.deltaToken = firstPage.DeltaLink
		c.deltaTokenMu.Unlock()
	}

	// Invalidate dir caches for affected parents — they'll be re-fetched lazily
	// or on the next backgroundPrefetch cycle.
	if len(affectedParents) > 0 {
		c.cacheMu.Lock()
		for parentDP := range affectedParents {
			delete(c.dirs, parentDP)
		}
		c.cacheMu.Unlock()
	}

	if changed > 0 {
		log.Printf("[posixfs graph] delta poll: %d items changed, %d dirs invalidated", changed, len(affectedParents))
	}
	return nil
}

// ── Token helpers ─────────────────────────────────────────────────────────────

// readAccessToken parses rclone.conf and extracts the OAuth access_token for
// the named remote. The token field is stored as a JSON object on a single line:
//
//	token = {"access_token":"eyJ...","refresh_token":"...","expiry":"..."}
func readAccessToken(configFile, remote string) (string, error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return "", fmt.Errorf("read rclone.conf: %w", err)
	}

	inSection := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "["+remote+"]" {
			inSection = true
			continue
		}
		if inSection {
			if strings.HasPrefix(line, "[") {
				break // reached next section
			}
			if strings.HasPrefix(line, "token") {
				parts := strings.SplitN(line, "=", 2)
				if len(parts) != 2 {
					continue
				}
				tokenJSON := strings.TrimSpace(parts[1])
				var td struct {
					AccessToken string `json:"access_token"`
				}
				if err := json.Unmarshal([]byte(tokenJSON), &td); err != nil {
					return "", fmt.Errorf("parse token JSON for [%s]: %w", remote, err)
				}
				if td.AccessToken == "" {
					return "", fmt.Errorf("access_token is empty in rclone.conf [%s]", remote)
				}
				return td.AccessToken, nil
			}
		}
	}
	return "", fmt.Errorf("no token found for remote [%s] in %s", remote, configFile)
}
