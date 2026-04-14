# posixfs

A FUSE overlay that adds POSIX metadata (permissions, ownership, symlinks) to rclone-mounted OneDrive drives.

All file I/O passes through to the backing rclone mount at full speed. Only metadata operations (chmod, chown, symlink) are intercepted and stored in OneDrive file descriptions via the MS Graph API.

## Architecture

```
Sandboxes (LXC)
    │  (LXC disk device: source=/mnt/cloud/sandboxNN path=/mnt/MyDrive)
    ▼
posixfs FUSE overlay (/mnt/cloud/sandbox01..10)   ← user-facing
    │                        │
    │  (file I/O)            │  (chmod/chown/symlink/delete metadata)
    ▼                        ▼
rclone backing mounts        MS Graph API
(/mnt/.posixfs/sandbox01..10-backing)   PATCH/DELETE /drives/{id}/root:/{path}:
    │
    ▼
Microsoft OneDrive (one drive per sandbox, shared to service account)
```

**Single daemon, all mounts:**
- One `posixfs.service` manages all sandbox mounts
- One `/etc/posixfs/config.yaml` with a `mounts:` list
- SIGHUP triggers diff-based hot-reload — only changed/new/removed mounts are affected
- `ExecStartPost` runs `posixfs-reconnect` to re-attach LXC disk devices after restart

## Build

```bash
cd services/posixfs
go build -o posixfs .
```

## Setup

### 1. rclone OAuth

```bash
# Authenticate (interactive)
rclone config  # name it "onedrive", type = onedrive, personal account

# Discover drive IDs for each sandbox user
rclone --config /etc/rclone/rclone.conf backend drives onedrive:
# Lists all drives accessible to the service account (including "shared with me")
```

### 2. posixfs config

```bash
sudo mkdir -p /etc/posixfs
sudo cp config.yaml.example /etc/posixfs/config.yaml
# Edit: add drive_id for each sandbox
```

### 3. Install and start

```bash
sudo install -Dm755 posixfs /usr/local/bin/posixfs
sudo install -Dm755 posixfs-reconnect.sh /usr/local/bin/posixfs-reconnect
sudo install -Dm644 posixfs.service /etc/systemd/system/posixfs.service
sudo systemctl daemon-reload
sudo systemctl enable --now posixfs
```

### 4. Share mounts into sandboxes (LXC disk devices)

```bash
lxc config device add core-extra1-sandbox01 MyDrive disk \
  source=/mnt/cloud/sandbox01 path=/mnt/MyDrive
# Repeat for each sandbox
```

After the initial setup, `posixfs-reconnect` handles re-attaching devices automatically on every posixfs restart.

## Hot-reload

Add a new sandbox mount:
1. Edit `/etc/posixfs/config.yaml` — add an entry to `mounts:`
2. `systemctl reload posixfs` (sends SIGHUP)

Running mounts are unaffected. Only the new mount is started.

**Changing `log_level`** (e.g. enabling debug) also requires a SIGHUP — the manager detects the change and restarts all mounts to pick up the new flag.

## Config Reference

See `config.yaml.example` for the full annotated reference.

```yaml
rclone:
  config_file: /etc/rclone/rclone.conf   # shared OAuth token store
  remote: onedrive                        # remote name in rclone.conf
  backing_dir: /mnt/.posixfs             # parent for rclone backing mounts
  cache_dir: /var/cache/posixfs          # parent for rclone VFS caches
  args: >                                # flags passed to every rclone mount
    --vfs-cache-mode full
    --vfs-cache-max-size 5G
    ...

metadata:
  overlay_dir: /mnt/cloud              # parent for user-facing FUSE overlays
  ownership: mount_user                  # mount_user (default) or preserve
  default_uid: 1001                      # default UID for files with no stored metadata (0 = process UID)
  default_gid: 1001                      # default GID for files with no stored metadata (0 = process GID)
  log_level: info                        # "info" or "debug" (debug = per-op FUSE trace)

mounts:
  - name: sandbox01
    drive_id: b!abc123...               # OneDrive drive ID
    path: ""                            # sub-path in drive (empty = root)
  - name: sandbox02
    drive_id: b!def456...
  - name: shared-storage
    drive_id: b!ghi789...
    default_uid: 1001                   # per-mount override (takes priority over global default)
    default_gid: 1001
```

**UID/GID resolution order** (highest priority first):
1. Per-mount `default_uid`/`default_gid`
2. Global `metadata.default_uid`/`default_gid`
3. posixfs process UID/GID (fallback when all above are 0)

**LXC idmap offset** — LXC unprivileged containers map UIDs: `container_uid = host_uid - Hostid`. All core-extra1 sandbox containers use `Hostid=1000000`, so `default_uid = 1000000 + desired_container_uid`. The sandbox user is uid=1001 inside every container → `default_uid: 1001001`.

**`ownership: mount_user`** — when set (the default), posixfs always reports `defUID`/`defGID` for all files, ignoring any UID/GID stored in OneDrive descriptions. This is the correct mode for LXC container mounts where a fixed owner is desired. Use `preserve` only on single-machine setups where stored UIDs match the host directly.

## How it works

### File I/O (passthrough)

All read/write/open/close operations pass directly to the rclone backing mount via go-fuse's LoopbackNode. posixfs adds zero overhead to data path operations.

### Metadata (intercepted)

| Operation | What posixfs does |
|-----------|-------------------|
| `chmod` | Updates dirty cache immediately; enqueues PROPPATCH for flush worker |
| `chown` | Updates dirty cache immediately; enqueues PROPPATCH for flush worker |
| `mv` | Migrates cache entry old→new path; re-queues any pending PROPPATCH under new path |
| `stat` | Returns backing FS attrs merged with cached POSIX metadata (cache hit = no API call) |
| `ls -l` | Served from delta cache (no rclone or Graph API call after warm) |
| `ln -s` | Creates regular file on backing FS + PROPPATCH with `type=symlink target=...` |
| `readlink` | Returns target from metadata cache (not file content) |
| `rm file` | Returns success immediately; async Graph API DELETE via delete worker |
| `rm -rf dir` | Single Graph API recursive DELETE; ~450ms regardless of tree size |

Metadata is stored in the OneDrive `description` field:
```
[webdav] uid=1000 gid=1000 mode=755 type=symlink target=/path
```

Mode is stored in octal. `mode=0` (chmod 000) is fully supported — posixfs uses a `HasMode` flag internally to distinguish "mode was explicitly set to 0" from "no mode stored yet". The FUSE mount uses `NullPermissions: true` to prevent go-fuse from silently replacing a zero mode with 0644.

### Token lifecycle

rclone manages the OAuth2 token refresh automatically, writing updated tokens back to `rclone.conf`. posixfs watches `rclone.conf` mtime and re-reads the `access_token` when it changes. No restarts needed on token refresh.

### Delta cache warm

On mount start, posixfs queries the Graph API delta endpoint to fetch all drive items in 1–3 paginated calls. This populates:
- **Item cache** — path → metadata for every file/dir (used by `stat`, `ls -la`)
- **Dir listing cache** — path → children list (used by `ls`, Readdir)

After the warm, all metadata traversal is served from memory. A background goroutine polls for incremental changes every 5 minutes using the saved delta token.

On startup, posixfs also pre-reads every known directory from the rclone backing mount (`os.ReadDir`) to warm rclone's VFS dir cache. Without this, the first traversal after restart reads each directory from OneDrive (~250ms/dir). With both caches warm, `ls -lR` on an 18-dir tree takes ~18ms vs ~12s cold.

**Readdir fast path** — after WarmCache, `Readdir` is served entirely from the delta cache without touching rclone's VFS. Before the fix, each directory listing cost one rclone round-trip (~250ms). An XFCE scan of 42 directories dropped from ~26 seconds to ~150ms.

**WarmCache deduplication** — the `byParent` map uses `davPath` as key (not append) so if the Graph API delta returns the same item multiple times (e.g. after repeated creates), only the last occurrence is kept. Without this, duplicate entries appear in directory listings.

### Dirty cache + flush worker

Since rclone uploads files in the background (write-back), a file may not exist on OneDrive when posixfs tries to send a PATCH for its metadata:

1. **Dirty cache** — metadata stored in local in-memory cache marked "dirty". Network fetches cannot overwrite dirty entries. `stat` returns correct values immediately.
2. **Flush worker** — a single background goroutine owns all PROPPATCH retries. Wakes within 200ms of a new write (via channel signal) or on a 30s fallback timer. No per-write goroutines.
3. **Batch PATCH** — pending writes are grouped into Graph API `$batch` calls (up to 20 per batch), reducing N individual API calls to ceil(N/20) for bulk operations like `chmod -R`.
4. **Retry on 404** — if the batch PATCH returns 404 (file not yet uploaded by rclone), the item stays in the pending queue and is retried on the next flush cycle.
5. **Expiry** — pending entries not synced after 1 hour are abandoned. The dirty cache entry is invalidated so the next `stat` fetches fresh data from OneDrive.

### Async batch delete

File deletion (`Unlink`) is fully asynchronous:

1. posixfs marks the path as deleted in the cache → subsequent `Lookup` returns `ENOENT` immediately
2. The deletion is enqueued in the delete worker queue
3. A background goroutine batches up to 20 `DELETE` requests per Graph API `$batch` call
4. On 404 (file already gone, e.g. parent dir was deleted by `Rmdir`): treated as success
5. After Graph API DELETE succeeds, best-effort `os.Remove` cleans up the rclone VFS cache entry

This means `Unlink` always returns to the kernel instantly. The actual OneDrive deletion happens asynchronously.

**Directory delete** (`Rmdir`) remains synchronous: a single Graph API `DELETE` recursively removes the entire directory tree (~450ms regardless of depth or file count).

**Measured performance** for deleting a 500-entry tree (20 subdirs × 20 files + 80 root files):

| Phase | Before | After |
|-------|--------|-------|
| XFCE scan (42 Readdirs) | ~26s | ~0.15s |
| Delete (480 Unlinks + 42 Rmdirs) | ~4min | ~9.5s |
| Total | ~4min 26s | ~9.5s |

### Rename metadata migration

`mv foo bar` migrates the item cache entry from the old path to the new path immediately. If there was a pending PROPPATCH for the old path, it is re-queued under the new path. This ensures `stat` on the new path returns correct permissions without a network round-trip, and unsaved metadata is not lost on rename.

### Debug logging

Set `log_level: debug` in `/etc/posixfs/config.yaml` and send SIGHUP (`systemctl reload posixfs`) to enable per-operation FUSE trace logging. Every `Lookup`, `Getattr`, `Readdir`, `Unlink`, `Rmdir`, `Rename`, etc. is logged with path and result to the systemd journal:

```
[posixfs/sandbox01] Lookup parent="foo" name="bar" → ok mode=0755
[posixfs/sandbox01] Rmdir parent="foo" name="bar" childDP="foo/bar" → fast delete ok
```

Restore with `log_level: info` + SIGHUP.

## Performance

| Scenario | Cold (after restart) | Warm (caches populated) |
|----------|---------------------|------------------------|
| `ls -lR` 18-dir tree | ~500ms (backing warm) | ~18ms |
| `stat` single file | ~0ms (cache hit) | ~0ms |
| `chmod` single file | immediate (async) | immediate (async) |
| `chmod -R` 100 files | async, 5 `$batch` calls | async, 5 `$batch` calls |
| `rm file` | immediate (async delete) | immediate (async delete) |
| `rm -rf` 500-entry tree | ~9.5s total | ~9.5s total |
| delta poll | 1–3 API calls/5min | 1 API call/5min |

### Overlay directory locking

The overlay mount point (e.g. `/mnt/cloud/sandbox01`) is set to `mode 0000 root:root` when posixfs is not running:

- **Before each mount attempt** — `chmod 0000` is applied before rclone and FUSE start. If either fails, the directory stays locked.
- **After each unmount** — `chmod 0000` is applied after FUSE unmount and rclone stop.

This prevents LXC containers from writing directly to the host filesystem when posixfs is down. The container's "root" is host UID 1000000 (not host UID 0), so `mode 0000 root:root` blocks all container access. Host root (posixfs, rclone, LXC disk device setup) is unaffected since UID 0 bypasses DAC checks on directories.

When FUSE is active the kernel routes all VFS operations to the posixfs daemon — the underlying directory mode is not consulted.

### LXC disk device reconnect

When posixfs restarts, running LXC containers lose their FUSE mount reference — the kernel's bind-mount inside each container points to the old FUSE instance, which is now gone. `posixfs-reconnect` runs automatically via `ExecStartPost` after every restart:

1. Waits until all configured posixfs mounts are active (`fuse.posixfs` in mount table)
2. Scans all running LXC containers for disk devices with `source` under `overlay_dir`
3. Removes and re-adds each matching device so the container gets the live FUSE mount

This is transparent to container users — the reconnect takes ~1–2 seconds per device and requires no container restart.

To reconnect manually:
```bash
lxc config device remove core-extra1-sandbox10 MyDrive
lxc config device add core-extra1-sandbox10 MyDrive disk \
  source=/mnt/cloud/sandbox10 path=/mnt/MyDrive
```

## Limitations

- **No permission enforcement** — posixfs reports correct modes but does not enforce them (FUSE default). Add `default_permissions` mount option if needed.
- **No hard links** — OneDrive does not support hard links.
- **Symlinks are files** — on the backing FS, symlinks are stored as regular files with human-readable content. Only posixfs interprets them as symlinks.
- **Metadata durability** — if posixfs crashes before the flush worker syncs dirty entries, unsaved metadata is lost. Items are retried for up to 1 hour before being abandoned.
- **Delete durability** — if posixfs crashes before the delete worker processes queued `Unlink` operations, the files survive on OneDrive (they appear deleted to posixfs users but exist on the backing drive). On restart, the files reappear since the deleted set is in-memory only.
