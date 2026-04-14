# posixfs: OneDrive Native Mount + Host-Level Deployment Plan

## Overview

Rewrite posixfs to use rclone's native OneDrive backend (replacing WebDAV via Cloudflare Worker).
Deploy at host level (core-extra1) and share mounts into sandboxes via LXC disk devices.
Remove all CF JWT / CF Worker dependency from posixfs.

---

## Architecture

```
Host (core-extra1)
│
├── /etc/rclone/rclone.conf          ← ONE file, ONE [onedrive] remote, ONE token pair
│
├── /etc/posixfs/
│   ├── sandbox01/config.yaml        ← drive_id + paths for sandbox01
│   ├── sandbox02/config.yaml
│   └── ...
│
├── posixfs@sandbox01.service (HOST)
│   ├── rclone mount --onedrive-drive-id <id> onedrive: → /mnt/.posixfs/sandbox01-backing
│   └── FUSE overlay → /mnt/posixfs/sandbox01
│
├── posixfs@sandbox02.service (HOST)
│   └── ...  (×10 sandboxes)
│
LXC disk devices:
    lxc config device add core-extra1-sandbox01 onedrive disk \
      source=/mnt/posixfs/sandbox01 path=/mnt/onedrive
    lxc config device add core-extra1-sandbox02 onedrive disk \
      source=/mnt/posixfs/sandbox02 path=/mnt/onedrive
```

---

## Drive ID Design: Two Scenarios

Both scenarios use identical code paths — only `drive_id` + `path` differ per instance.

### Scenario 1: Service account owns the drive, subfolders per sandbox

```
drive_id = <service_account_drive_id>   (same for all instances)
path     = /sandbox01                   (or /Sandboxes/sandbox01)
```

Service account's OneDrive contains one subfolder per sandbox. Each posixfs instance mounts a different subfolder of the same drive.

### Scenario 2: Each user shares their own OneDrive folder to the service account

```
drive_id = <user_personal_drive_id>     (unique per sandbox — visible as "shared with me")
path     = /                            (root of user's shared drive/folder)
```

Service account mounts each user's shared drive using the user's `drive_id`.
Discovery: `rclone backend drives onedrive:` lists all accessible drives with IDs.
Run once per user, record the `drive_id`, put it in that sandbox's `config.yaml`.

Both scenarios are fully supported by rclone's `--onedrive-drive-id` flag.

---

## rclone.conf (one shared file)

```ini
[onedrive]
type          = onedrive
client_id     = <app_client_id>
client_secret = <app_client_secret>
token         = {"access_token":"...","refresh_token":"...","expiry":"..."}
drive_type    = personal
```

- No per-sandbox sections — drive targeting is done via `--onedrive-drive-id` at launch time.
- Multiple rclone processes sharing one rclone.conf is safe: Microsoft personal OneDrive allows
  concurrent token refreshes from the same refresh_token (last write wins; refresh_token stays valid).

---

## posixfs Config Schema (new)

`/etc/posixfs/sandbox01/config.yaml`:

```yaml
mount:
  backing: /mnt/.posixfs/sandbox01-backing   # rclone internal mount (managed by posixfs)
  overlay: /mnt/posixfs/sandbox01            # LXC disk device shares this into sandbox

rclone:
  config_file: /etc/rclone/rclone.conf       # shared rclone.conf with OAuth token
  remote: onedrive                           # remote name in rclone.conf
  drive_id: <sandbox01_drive_id>             # which OneDrive drive to mount
  path: ""                                   # sub-path within drive (empty = root)
  cache_dir: /tmp/posixfs-sandbox01          # per-instance VFS cache (avoid zombie cross-contamination)
  args: >
    --vfs-cache-mode full
    --vfs-cache-max-size 5G
    --dir-cache-time 5m
    --vfs-write-back 0s
    --transfers 8
    --retries 5
    --retries-sleep 1s
    --timeout 30s

metadata:
  drive_id: <sandbox01_drive_id>             # same drive_id — used for Graph API calls
  path: ""                                   # metadata root path within drive
  ownership: mount_user
  log_level: info
```

No `auth` section. Token is read automatically from `rclone.config_file`.

---

## rclone Launch Command (built by posixfs)

```bash
rclone mount \
  --config /etc/rclone/rclone.conf \
  --onedrive-drive-id <drive_id> \
  --cache-dir /tmp/posixfs-sandbox01 \
  --vfs-cache-mode full \
  --vfs-cache-max-size 5G \
  --dir-cache-time 5m \
  --vfs-write-back 0s \
  --transfers 8 \
  --retries 5 \
  --retries-sleep 1s \
  --timeout 30s \
  onedrive: \                          # remote: (no path — drive_id handles targeting)
  /mnt/.posixfs/sandbox01-backing
```

When `path` is non-empty (scenario 1 subfolder):
```bash
  onedrive:sandbox01 \                 # remote:path
```

---

## Metadata: MS Graph API (replaces WebDAV PROPPATCH)

Using drive-scoped endpoints — works for both service account's own drive and shared drives:

```
# Read item metadata
GET https://graph.microsoft.com/v1.0/drives/{drive_id}/root:/{path}:
    ?$select=description,name,size,file,folder,lastModifiedDateTime,id

# List directory children
GET https://graph.microsoft.com/v1.0/drives/{drive_id}/root:/{path}:/children
    ?$select=name,size,description,file,folder,lastModifiedDateTime,id

# Write POSIX metadata (chmod, symlink)
PATCH https://graph.microsoft.com/v1.0/drives/{drive_id}/root:/{path}:
      {"description": "[webdav] uid=1000 gid=1000 mode=755"}
```

Auth: Bearer token. Token source: parse `access_token` from `token` JSON field in `rclone.conf`.

Token lifecycle:
- rclone auto-refreshes `access_token` (~1hr expiry) using `refresh_token` and writes back to `rclone.conf`
- posixfs watches `rclone.conf` mtime → re-reads `access_token` when changed → updates Graph API client
- No rclone restart needed on token refresh — rclone manages its own token internally

Metadata format unchanged: `[webdav] uid=1000 gid=1000 mode=755 [type=symlink target=/path]`
`parseDescription` / `buildDescription` in `metadata.go` are identical.

---

## Code Changes

| File | Action | Detail |
|------|--------|--------|
| `config.go` | Rewrite | Remove `AuthConfig`, WebDAV fields; add `rclone.config_file`, `rclone.drive_id`, `rclone.path`, `metadata.drive_id`, `metadata.path` |
| `rclone.go` | Simplify | Use `--config` + `--onedrive-drive-id`; remove JWT injection; remove `WatchJWTFile` / restart logic; add `ReadTokenFromConf()` |
| `graph.go` | **New** | MS Graph API client: `GetItem`, `ListChildren`, `SetDescription`; Bearer auth; same in-memory dirty cache as current `webdav.go` |
| `main.go` | Simplify | Remove `waitForJWT`, JWT watcher goroutine; add rclone.conf mtime watcher → `graphClient.RefreshToken()` |
| `overlay.go` | Minor | Rename call sites: `Propfind` → `GetItem`/`ListChildren`, `Proppatch` → `SetDescription` |
| `metadata.go` | **Unchanged** | `Meta`, `parseDescription`, `buildDescription` identical |
| `webdav.go` | **Delete** | Fully replaced by `graph.go` |
| `posixfs@.service` | Update | Host-level deployment; `User=root` (FUSE `allow_other` requires root) |

---

## Host Directory Layout

```
/etc/rclone/
  rclone.conf                          ← master OAuth token (one [onedrive] remote)

/etc/posixfs/
  sandbox01/
    config.yaml                        ← posixfs config (drive_id, paths, metadata)
  sandbox02/
    config.yaml
  ...

/mnt/
  .posixfs/                            ← hidden rclone backing mounts
    sandbox01-backing/
    sandbox02-backing/
    ...
  posixfs/                             ← user-facing FUSE overlays
    sandbox01/                         ← LXC disk device source for sandbox01
    sandbox02/
    ...
```

---

## LXC Disk Device Setup (per sandbox)

```bash
# Add OneDrive mount to sandbox
lxc config device add core-extra1-sandbox01 onedrive disk \
  source=/mnt/posixfs/sandbox01 \
  path=/mnt/onedrive

# Verify inside sandbox
lxc exec core-extra1-sandbox01 -- ls /mnt/onedrive
```

Requires on host (`/etc/fuse.conf`): `user_allow_other`
posixfs mount option: `--allow-other`

---

## Systemd Service (host-level)

`posixfs@.service` (template unit, installed on HOST at `/etc/systemd/system/`):

```ini
[Unit]
Description=posixfs OneDrive mount for %i
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
ExecStart=/usr/local/bin/posixfs --config /etc/posixfs/%i/config.yaml
Restart=on-failure
RestartSec=5
KillSignal=SIGTERM
TimeoutStopSec=310

[Install]
WantedBy=multi-user.target
```

Enable per sandbox:
```bash
systemctl enable --now posixfs@sandbox01
systemctl enable --now posixfs@sandbox02
```

For alwaysOn sandboxes (sandbox03, sandbox07, sandbox10): enable permanently.
For others: start/stop coordinated with sandbox lifecycle (future: gateway hook).

---

## Open Questions

1. **`allow_other` on core-extra1**: Is `user_allow_other` already set in `/etc/fuse.conf`?
   If not: `echo 'user_allow_other' >> /etc/fuse.conf`

2. **drive_id discovery for scenario 2**:
   Run once per user: `rclone --config /etc/rclone/rclone.conf backend drives onedrive:`
   Lists all drives accessible to the service account (including "shared with me").
   Record each user's `drive_id` and populate their `config.yaml`.

3. **Scenario 1 folder structure**: If using service account's own drive with subfolders,
   confirm top-level path convention (e.g. `/sandbox01` or `/Sandboxes/sandbox01`).

4. **rclone.conf concurrent writes**: Accept last-write-wins for token refresh across
   10 rclone processes, or use a token-refresh daemon + read-only copies per instance?
   Recommendation: accept concurrent writes (safe for personal OneDrive).

---

## What Is NOT Changing

- FUSE overlay logic (`overlay.go`) — passthrough + metadata intercept, unchanged
- Metadata format — `[webdav] uid=... gid=... mode=...` description string, unchanged
- In-memory dirty cache — same logic (moved into `graph.go`)
- `posixfs@.service` template pattern — same structure, now on HOST not container
- `metadata.go` — `Meta` struct, `parseDescription`, `buildDescription` identical
