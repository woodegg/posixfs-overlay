# Operations

This document collects the deployment and runtime details that were previously embedded in the original README.

## Hot reload behavior

`posixfs` supports diff-based reload on `SIGHUP`.

When `/etc/posixfs/config.yaml` changes:

- new mounts are started
- removed mounts are stopped
- mounts with changed `drive_id`, `path`, `default_uid`, or `default_gid` are restarted
- unchanged mounts keep running

Changing `metadata.log_level` also restarts all mounts so FUSE debug settings take effect consistently.

## Config notes

See [../config.yaml.example](../config.yaml.example) for the full annotated example.

UID/GID resolution order:

1. per-mount `default_uid` / `default_gid`
2. global `metadata.default_uid` / `metadata.default_gid`
3. process uid/gid

For unprivileged LXC containers, the common pattern is:

```text
host_uid = hostid + container_uid
```

If `Hostid=1000000` and the intended in-container user is `1001`, use:

```yaml
default_uid: 1001001
default_gid: 1001001
```

With `ownership: mount_user`, `posixfs` always reports those configured ids on read, regardless of stored remote metadata.

## Debug logging

Set:

```yaml
metadata:
  log_level: debug
```

Then reload:

```bash
systemctl reload posixfs
journalctl -u posixfs -f
```

Example trace lines:

```text
[posixfs/sandbox01] Lookup parent="foo" name="bar" -> ok mode=0755
[posixfs/sandbox01] Rmdir parent="foo" name="bar" childDP="foo/bar" -> fast delete ok
```

Restore normal verbosity with `log_level: info` followed by another reload.

## Performance notes

| Scenario | Cold (after restart) | Warm (caches populated) |
|----------|----------------------|-------------------------|
| `ls -lR` 18-dir tree | ~500ms (backing warm) | ~18ms |
| `stat` single file | ~0ms (cache hit) | ~0ms |
| `chmod` single file | immediate (async) | immediate (async) |
| `chmod -R` 100 files | async, 5 `$batch` calls | async, 5 `$batch` calls |
| `rm file` | immediate (async delete) | immediate (async delete) |
| `rm -rf` 500-entry tree | ~9.5s total | ~9.5s total |
| delta poll | 1-3 API calls/5min | 1 API call/5min |

The largest performance wins come from:

- serving `Readdir` from the delta cache after warmup
- warming `rclone` directory cache on startup
- batching Graph metadata writes
- batching Graph deletes

Measured delete improvement for a 500-entry tree:

| Phase | Before | After |
|-------|--------|-------|
| XFCE scan (42 `Readdir`s) | ~26s | ~0.15s |
| Delete (480 `Unlink`s + 42 `Rmdir`s) | ~4min | ~9.5s |
| Total | ~4min 26s | ~9.5s |

## Overlay directory locking

The overlay mount point, for example `/mnt/cloud/sandbox01`, is forced to `0000 root:root` when `posixfs` is not mounted.

This happens:

- before each mount attempt
- after each unmount

The purpose is to prevent containers from writing directly to the host directory when the FUSE layer is absent. When FUSE is active, the kernel routes filesystem operations to `posixfs`, so the underlying directory mode is not consulted.

## LXC disk device reconnect

After a `posixfs` restart, an LXC disk device may still point at the dead FUSE mount instance. `posixfs-reconnect` runs via `ExecStartPost` and repairs those bindings.

It:

1. waits until all configured `posixfs` mounts are active
2. scans running LXC containers for disk devices whose `source` lives under `overlay_dir`
3. removes and re-adds each matching device

Manual reconnect example:

```bash
lxc config device remove core-extra1-sandbox10 MyDrive
lxc config device add core-extra1-sandbox10 MyDrive disk \
  source=/mnt/cloud/sandbox10 path=/mnt/MyDrive
```

## Limitations

- Permission bits are reported but not enforced by default
- Hard links are not supported
- Symlinks are stored as regular files on the backing filesystem
- Metadata can be lost if the daemon crashes before dirty entries flush
- Queued async deletes are in-memory and can be lost on crash
- Not every global config field currently triggers an automatic per-mount restart on reload
