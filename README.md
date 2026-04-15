# posixfs

`posixfs` is a FUSE overlay that adds POSIX-style metadata to `rclone`-mounted OneDrive storage.

It is designed for environments where OneDrive is the durable backing store, but Linux users or containers still need stable ownership, permission bits, symlink semantics, and predictable directory behavior. File data continues to flow through `rclone`; `posixfs` only intercepts metadata operations and persists them through the Microsoft Graph API.

## Why this exists

OneDrive and `rclone` are good at moving file content, but they do not behave like a native POSIX filesystem for:

- `chmod` / `chown`
- symbolic links
- consistent owner mapping into unprivileged containers
- fast metadata-heavy directory scans after warmup

`posixfs` fills that gap by layering a metadata-aware FUSE filesystem on top of an `rclone` backing mount.

## Key features

- Single daemon managing many OneDrive mounts
- Full-speed passthrough for file reads and writes
- POSIX metadata stored in OneDrive item descriptions
- Async batched metadata writes through Microsoft Graph `$batch`
- Async batched file deletes for low-latency `rm`
- Delta-cache warmup for fast `stat`, `ls`, and `readdir`
- Diff-based hot reload on `SIGHUP`
- Optional fixed ownership projection for LXC-style container mounts
- Automatic reconnect helper for LXC disk devices after daemon restart

## Architecture

```text
Sandboxes / hosts
    │
    │  user-visible mountpoints
    ▼
posixfs FUSE overlay
    │                     │
    │ file I/O            │ chmod/chown/symlink/delete metadata
    ▼                     ▼
rclone backing mounts     Microsoft Graph API
    │
    ▼
OneDrive
```

Operationally, one `posixfs` process manages all configured mounts:

- one shared `/etc/posixfs/config.yaml`
- one `rclone` subprocess per mount
- one FUSE overlay per mount
- one Graph client per mount
- one credential source per mount, resolved from that mount's `source.config_file` and `source.remote`

For the full internal design and background-worker behavior, see [docs/architecture.md](docs/architecture.md).
For notes on the real metadata bugs found during live testing and how they were fixed, see [docs/bug-investigation.md](docs/bug-investigation.md).
For the synthetic benchmark suite and repeatable performance-test workflow, see [docs/performance-testing.md](docs/performance-testing.md).

## How it works

### Data path

All normal file I/O passes through to the backing `rclone` mount via `go-fuse` loopback behavior. The goal is to keep the data path simple and avoid slowing down reads and writes.

### Metadata path

`posixfs` intercepts metadata-related operations and stores POSIX state in the OneDrive `description` field:

```text
[webdav] uid=1000 gid=1000 mode=755 type=symlink target=/path
```

The metadata layer covers:

- `chmod`
- `chown`
- symlink create / read
- rename metadata migration
- directory listing metadata
- asynchronous delete masking

### Cache model

`posixfs` maintains an in-memory cache of item metadata and directory listings:

- cache warm on startup using the Graph delta endpoint
- incremental refresh every 5 minutes
- dirty-entry protection so network refreshes do not overwrite local unsynced changes
- startup warming of backing directories to populate `rclone` VFS cache

This is the main reason warm directory scans are fast.

## Mount lifecycle

For each configured mount, `posixfs`:

1. creates backing, overlay, and cache directories
2. cleans stale FUSE mounts from earlier crashes
3. locks the overlay directory with mode `0000`
4. starts `rclone mount`
5. waits for the backing mount to become active
6. creates the Graph metadata client
7. starts the FUSE overlay
8. launches background workers for metadata flush, delete batching, and delta sync

If `rclone` dies unexpectedly, the mount instance stops and the manager's retry path attempts recovery.

## Configuration

The runtime config lives in `/etc/posixfs/config.yaml`. See [config.yaml.example](config.yaml.example) for the annotated version.

Top-level sections:

- `version`: schema version, currently `2`
- `defaults`: shared source, path-root, and metadata settings used to reduce repetition
- `mounts`: list of OneDrive mounts managed by the daemon

Example:

```yaml
version: 2

defaults:
  source:
    config_file: /etc/rclone/rclone.conf
    remote: onedrive
    args: >
      --vfs-cache-mode writes
      --dir-cache-time 5m
      --vfs-write-back 2s
  paths:
    overlay_root: /mnt/cloud
    backing_root: /mnt/.posixfs
    cache_root: /var/cache/posixfs
    backing_suffix: -backing
  metadata:
    ownership: mount_user
    default_uid: 1001001
    default_gid: 1001001
    log_level: info

mounts:
  - name: sandbox01
    source:
      drive_id: b!abc123...
      path: ""
  - name: sandbox02
    source:
      config_file: /etc/rclone/other-user.conf
      remote: shared
      drive_id: b!def456...
      path: Projects/team-a
```

By default, local paths are derived from the defaults roots:

- `overlay_path = overlay_root + "/" + mount.name`
- `backing_path = backing_root + "/" + mount.name + backing_suffix`
- `cache_dir = cache_root + "/" + mount.name`

Each mount can override any of those with explicit `paths.overlay_path`, `paths.backing_path`, or `paths.cache_dir`.

### Ownership modes

`metadata.ownership` controls how uid/gid are reported:

- `mount_user`: all files appear owned by the configured default uid/gid
- `preserve`: use stored uid/gid from OneDrive metadata when present

`mount_user` is the intended mode for LXC or other containerized environments where the host uid must map to a stable in-container uid.

### UID/GID resolution order

Highest priority first:

1. per-mount `default_uid` / `default_gid`
2. `defaults.metadata.default_uid` / `defaults.metadata.default_gid`
3. the uid/gid of the `posixfs` process

## OAuth and OneDrive setup

Each mount reads its current OAuth access token from its resolved `source.config_file` and `source.remote`. `rclone` remains responsible for token refresh.

Typical setup:

```bash
rclone config
rclone --config /etc/rclone/rclone.conf backend drives onedrive:
```

The repository includes [rclone.conf.example](rclone.conf.example) as a template only. Different mounts may point at different `rclone.conf` files and remotes. Do not commit populated runtime configs.

## Build

```bash
go build -o posixfs .
```

## Install

### 1. Prepare config

```bash
sudo mkdir -p /etc/posixfs
sudo cp config.yaml.example /etc/posixfs/config.yaml
```

Edit the file and fill in real `source.drive_id` values for each mount. Add per-mount `source.config_file` / `source.remote` overrides only where a mount should not inherit the defaults.

### 2. Install binaries and service

```bash
sudo install -Dm755 posixfs /usr/local/bin/posixfs
sudo install -Dm755 posixfs-reconnect.sh /usr/local/bin/posixfs-reconnect
sudo install -Dm644 posixfs.service /etc/systemd/system/posixfs.service
sudo systemctl daemon-reload
sudo systemctl enable --now posixfs
```

### 3. Expose mounts to containers

Example LXC disk device:

```bash
lxc config device add core-extra1-sandbox01 MyDrive disk \
  source=/mnt/cloud/sandbox01 path=/mnt/MyDrive
```

## Hot reload

The daemon supports diff-based reload on `SIGHUP`.

Typical workflow:

1. edit `/etc/posixfs/config.yaml`
2. run `systemctl reload posixfs`

Reload behavior:

- new mounts are started
- removed mounts are stopped
- changed mounts are restarted
- unchanged mounts keep running

Any change to a mount's effective source, local paths, args, or metadata settings restarts that mount on reload.

## Debugging and operations

For the deeper operational notes, performance tables, reload semantics, and container reconnect details, see [docs/operations.md](docs/operations.md).

### Enable debug logging

Set:

```yaml
defaults:
  metadata:
    log_level: debug
```

Then reload:

```bash
sudo systemctl reload posixfs
journalctl -u posixfs -f
```

This enables per-operation trace logs such as `Lookup`, `Getattr`, `Readdir`, `Unlink`, and `Rename`.

### Overlay directory locking

When `posixfs` is not mounted, the overlay directory is set to `0000 root:root`.

This is a safety measure: if the FUSE layer is down, containers should not silently write into the host directory and bypass OneDrive. When the FUSE mount is active, the underlying directory mode no longer matters because the kernel routes operations into the FUSE server.

### LXC reconnect helper

After a daemon restart, existing LXC disk-device bindings may still reference the old FUSE mount. `posixfs-reconnect` runs from `ExecStartPost` and re-attaches matching devices once all mounts are available.

Manual example:

```bash
lxc config device remove core-extra1-sandbox10 MyDrive
lxc config device add core-extra1-sandbox10 MyDrive disk \
  source=/mnt/cloud/sandbox10 path=/mnt/MyDrive
```

## Performance characteristics

The project is optimized for metadata-heavy workloads after warmup.

| Scenario | Cold | Warm |
|----------|------|------|
| `ls -lR` on 18-dir tree | ~500ms | ~18ms |
| `stat` single file | ~0ms | ~0ms |
| `chmod` single file | immediate, async flush | immediate, async flush |
| `chmod -R` 100 files | async, 5 `$batch` calls | async, 5 `$batch` calls |
| `rm file` | immediate, async delete | immediate, async delete |
| `rm -rf` 500-entry tree | ~9.5s total | ~9.5s total |

Important performance ideas:

- metadata writes are batched
- file deletes are batched
- directory listings come from the delta cache after warmup
- startup warms both Graph metadata state and `rclone`'s backing directory cache

## Limitations

- Permission bits are reported, but not enforced unless additional FUSE mount options are introduced
- Hard links are not supported
- Symlinks are represented as regular files on the backing store and interpreted by `posixfs`
- Unsynced metadata can be lost if the daemon crashes before the flush worker persists it
- Queued async deletes are in-memory; a crash before flush means the item can reappear after restart
- Mount-level `source.args` replaces `defaults.source.args`; there is no append/merge behavior today

## Repository layout

- `main.go`: process entrypoint and signal handling
- `manager.go`: multi-mount orchestration and diff-based reload
- `mount.go`: lifecycle for one mount instance
- `overlay.go`: FUSE overlay behavior
- `graph.go`: Microsoft Graph API client and delta-cache logic
- `rclone.go`: `rclone` process management and RC calls
- `config.go`: YAML schema, defaults, and validation
- `metadata.go`: metadata encoding/decoding format
- `posixfs.service`: systemd unit
- `posixfs-reconnect.sh`: LXC reconnect helper
- `tools/`: operational helper scripts

## Development

Build and verify from the repo root:

```bash
go test ./...
go build -o posixfs .
gofmt -w *.go
```

There are currently no committed `*_test.go` files, so `go test ./...` is mainly a compile and package check.

## Security notes

- Do not commit real OAuth tokens or a populated `rclone.conf`
- Treat `config.yaml.example` and `rclone.conf.example` as templates only
- Be careful with `AllowOther` FUSE exposure and container bind-mounting strategy

## Status

This repository is operational code rather than a polished general-purpose storage product. It is most useful if you already run OneDrive through `rclone` and need a pragmatic POSIX metadata layer for Linux workloads.
