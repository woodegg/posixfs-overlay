# Architecture

This document preserves the deeper implementation notes behind `posixfs`.

## High-level flow

```text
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

One `posixfs` daemon manages all configured mounts. Each mount gets:

- one `rclone` subprocess
- one FUSE overlay
- one Graph API client

## File I/O versus metadata

### File I/O

All read, write, open, and close operations pass through to the backing `rclone` mount via `go-fuse` loopback behavior. `posixfs` tries to stay out of the data path.

### Metadata

These operations are intercepted and translated into metadata work:

| Operation | posixfs behavior |
|-----------|------------------|
| `chmod` | update dirty cache immediately, enqueue PROPPATCH |
| `chown` | update dirty cache immediately, enqueue PROPPATCH |
| `mv` | migrate cache old path to new path, re-queue pending metadata |
| `stat` | merge backing stat with cached POSIX metadata |
| `ls -l` | serve from delta cache after warmup |
| `ln -s` | create regular backing file and store `type=symlink target=...` |
| `readlink` | return target from metadata cache |
| `rm file` | return success immediately, queue async Graph delete |
| `rm -rf dir` | perform a single Graph recursive delete |

## Metadata format

POSIX metadata is stored in the OneDrive `description` field:

```text
[webdav] uid=1000 gid=1000 mode=755 type=symlink target=/path
```

Details:

- `mode` is stored in octal
- `mode=0` is valid and distinguished from “unset” using an internal `HasMode` flag
- symlinks are represented as regular files on the backing store and reinterpreted by `posixfs`

The FUSE mount enables `NullPermissions: true` so a stored zero mode is not silently replaced by `0644`.

## Token lifecycle

`rclone` owns OAuth refresh and writes updated tokens back to `rclone.conf`.

`posixfs` does not perform refresh itself. Instead it:

- reads `access_token` from the configured `rclone.conf`
- watches the file mtime
- re-reads the token when the file changes

This avoids daemon restarts on normal token rotation.

## Delta cache warm

On mount start, `posixfs` calls the Graph delta endpoint and populates:

- item cache: `path -> metadata`
- dir listing cache: `path -> children`

After warmup:

- `stat` and `ls -la` can hit the in-memory metadata cache
- `Readdir` can be served from the dir listing cache without touching `rclone`

A background goroutine polls for incremental changes every 5 minutes using the saved delta token.

`posixfs` also pre-reads every known directory from the backing `rclone` mount to warm `rclone`’s VFS dir cache. This avoids paying a remote round-trip the first time each directory is traversed after restart.

### Cache correctness detail

If the Graph delta stream returns the same item multiple times, warmup keeps only the last occurrence per path. This prevents duplicate directory entries after repeated create/update cycles.

## Dirty cache and flush worker

Because `rclone` may buffer uploads, metadata can be written before the corresponding file exists remotely.

`posixfs` handles that with:

1. a dirty in-memory cache entry updated immediately on local metadata change
2. a single background flush worker
3. batched Graph `$batch` PATCH requests
4. retry on remote `404` while the file is still in `rclone` write-back
5. expiry after 1 hour if the file never appears

This keeps `chmod` and `chown` responsive even when the backing upload is still in flight.

## Async batch delete

`Unlink` is intentionally asynchronous:

1. mark the path deleted in memory
2. return success to the kernel immediately
3. queue a Graph delete
4. batch up to 20 deletes per Graph `$batch`
5. best-effort remove the stale entry from `rclone` VFS cache afterward

This means file deletes feel immediate to clients.

Directory delete remains synchronous: a single Graph `DELETE` removes the full subtree.

## Rename metadata migration

Rename updates the local metadata cache from old path to new path immediately. Any pending unsynced metadata queued for the old path is reattached to the new path as well.

That avoids:

- stale cache hits on the old path
- unnecessary Graph round-trips on the new path
- lost metadata when rename happens before flush

## Lifecycle summary

For each mount, `posixfs`:

1. creates backing, cache, and overlay directories
2. lazily unmounts stale FUSE state if needed
3. locks the overlay directory
4. starts `rclone mount`
5. waits for the backing mount
6. creates the Graph client
7. mounts the FUSE overlay
8. starts flush, delete, delta-sync, and watchdog goroutines

If `rclone` exits unexpectedly, the mount is stopped and the manager retries startup in the background.
