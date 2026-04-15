# Bug Investigation Notes

This document records the two metadata bugs found during live end-to-end testing, how they were reproduced, how the root causes were isolated, and what code changes fixed them.

## Test setup

The failures were found against a real writable OneDrive drive using:

- `family.sys.connect` in `/home/ubuntu/.config/rclone/rclone.conf`
- `drive_id: C47A3F89A2398305`
- a local test binary built from this repo
- live configs under the repo root

The important point is that these were not pure unit-test failures. Both bugs only became obvious when the full stack was exercised:

1. `posixfs`
2. `rclone mount`
3. Microsoft Graph metadata reads and writes
4. restart and reload behavior

## Bug 1: persisted mode and symlink state disappeared after restart

### Symptom

Live testing on the personal drive initially showed:

- `chmod 600` looked correct before restart
- symlinks behaved correctly before restart
- after remount, the same file came back as mode `644`
- the same symlink came back as a regular file

Data content persisted. Only POSIX metadata appeared to regress.

### How it was found

The first manual smoke test did:

1. mount the drive through `posixfs`
2. create a file
3. `chmod 600`
4. create a symlink
5. restart `posixfs`
6. inspect mode and symlink type again

That showed the restart regression immediately.

### Investigation path

The first suspicion was that Graph writes were not flushing before shutdown. That turned out to be incomplete.

Direct Graph item fetches showed the correct `description` values still existed remotely, for example:

```text
[webdav] uid=0 gid=0 mode=600
[webdav] uid=0 gid=0 mode=777 type=symlink target=probe.txt
```

So the data was in OneDrive. The real failure was on read after restart.

The next check compared:

- direct item GETs through Graph
- the Graph delta endpoint used for cache warmup

Result:

- direct item GET returned `description`
- delta responses often omitted `description`, even when it existed

That meant `WarmCache()` and later delta updates were populating cache entries that looked structurally valid, but were missing the POSIX metadata needed to reconstruct mode and symlink state.

### Root cause

`posixfs` trusted delta-warmed metadata as if it were complete.

After restart:

1. delta warmup loaded items into cache
2. those cache entries were missing `description`
3. `getMeta()` read from that cache
4. mode and symlink information silently fell back to defaults

### Fix

The fix introduced a metadata completeness flag:

- `graph.go`: `DavItem.MetaKnown`

Behavior after the change:

- direct item fetches mark `MetaKnown=true`
- direct children listings mark `MetaKnown=true`
- delta-warmed items mark `MetaKnown=false`
- `overlay.go:getMeta()` forces a direct `propfindSingle()` when cached metadata is not known-complete

This preserved the performance benefits of delta warmup while preventing incomplete cache entries from being treated as authoritative for mode, uid/gid, or symlink type.

### Validation

The live restart test was rerun after the fix.

After remount:

- file mode remained `600`
- symlink came back as a real symlink
- `readlink` returned the expected target

## Bug 2: immediate symlink reads could fail before remote persistence

### Symptom

After adding a stronger live smoke test for `ownership: preserve`, the test sometimes failed before the restart phase. The failure happened during the initial local symlink verification:

- symlink creation succeeded
- immediate `readlink` could fail
- the failure showed up before metadata had been flushed remotely

This was easier to trigger in `preserve` mode because the new smoke script validated more local metadata paths before restart.

### How it was found

The new live smoke harness added:

- nested directory creation
- file write
- `chmod`
- optional `chown`
- symlink create
- rename
- reload
- restart persistence
- cleanup persistence

That wider coverage exposed a timing bug the earlier manual test did not catch.

### Investigation path

The key observation was that the failure happened before remote persistence was complete. That pointed away from Graph delta warmup and toward local cache behavior.

Reviewing the metadata path showed:

- local ops call `cacheSetDirty()`
- dirty entries are meant to protect local unsynced metadata from network overwrite
- `getMeta()` only trusts cached entries when `MetaKnown` is true

The problem was that dirty local entries were not being marked as metadata-known.

So the sequence became:

1. create symlink locally
2. cache contains the intended symlink metadata
3. entry is dirty, but `MetaKnown` is false
4. immediate `readlink` calls `getMeta()`
5. `getMeta()` distrusts the local cache and falls back to Graph
6. Graph does not yet have the symlink description
7. `Readlink()` sees a non-symlink and fails

### Root cause

Locally written metadata was correct, but it was not marked authoritative until after a network round-trip.

That is wrong for local correctness. A dirty local metadata write should be considered the source of truth until a later remote fetch replaces it.

### Fix

The fix was small and direct:

- `graph.go:cacheSetDirty()` now sets `item.MetaKnown = true`

That makes immediate local reads consistent with just-written metadata, while still keeping the dirty-entry protection already present in the cache.

A unit test was added:

- `graph_test.go:TestCacheSetDirtyMarksMetadataKnown`

### Validation

The preserve-mode live smoke was rerun after the fix and passed:

- immediate `readlink`
- persisted `chmod`
- persisted `chown`
- reload
- restart persistence
- cleanup persistence

## Test harness improvement

One operational lesson from this work is that fixed sleeps are not good persistence checks.

The early smoke tests used a simple delay before restart. That produced false negatives when Graph metadata writes were still retrying.

`tools/live-smoke.sh` now waits for remote state directly:

- file mode must appear in Graph `description`
- symlink metadata must appear in Graph `description`
- deletes must disappear from Graph before the cleanup restart check

That makes the test measure persistence correctness instead of queue timing.

## Files involved

- [graph.go](../graph.go)
- [overlay.go](../overlay.go)
- [tools/live-smoke.sh](../tools/live-smoke.sh)
- [graph_test.go](../graph_test.go)
- [metadata_test.go](../metadata_test.go)

## Practical takeaway

The main lesson is that this filesystem lives at the boundary between three different consistency models:

- local FUSE behavior
- `rclone` VFS behavior
- Graph metadata behavior

The bugs were found only after testing that full boundary, especially across restart and reload. Unit tests alone would not have exposed them.
