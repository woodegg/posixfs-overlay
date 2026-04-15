#!/bin/bash
# live-smoke.sh — end-to-end posixfs smoke test against a real remote.
#
# Coverage:
#   - mount startup
#   - nested directory create
#   - file write + chmod
#   - optional chown (when ownership: preserve)
#   - symlink create
#   - rename
#   - reload with config change (toggle log_level + SIGHUP)
#   - restart persistence
#   - cleanup persistence
#
# Usage:
#   tools/live-smoke.sh --config ./config.family.sys.connect.personal.test.yaml
#   tools/live-smoke.sh --config ./config.family.sys.connect.personal.preserve.test.yaml --binary /tmp/posixfs-live

set -euo pipefail

CONFIG=""
BINARY="./posixfs"
MOUNT_NAME=""
CHOWN_UID="${CHOWN_UID:-1234}"
CHOWN_GID="${CHOWN_GID:-1234}"
FLUSH_WAIT="${FLUSH_WAIT:-45}"
PERSIST_TIMEOUT="${PERSIST_TIMEOUT:-180}"
ORIG_ARGS=("$@")

while [[ $# -gt 0 ]]; do
    case "$1" in
        --config)
            CONFIG="$2"
            shift 2
            ;;
        --binary)
            BINARY="$2"
            shift 2
            ;;
        --mount)
            MOUNT_NAME="$2"
            shift 2
            ;;
        *)
            echo "unknown argument: $1" >&2
            exit 2
            ;;
    esac
done

if [[ -z "$CONFIG" ]]; then
    echo "--config is required" >&2
    exit 2
fi

if [[ ! -f "$CONFIG" ]]; then
    echo "config not found: $CONFIG" >&2
    exit 2
fi

if [[ ! -x "$BINARY" ]]; then
    echo "binary is not executable: $BINARY" >&2
    exit 2
fi

if [[ "$(id -u)" -ne 0 ]]; then
    exec sudo -E bash "$0" "${ORIG_ARGS[@]}"
fi

SUDO=""

TMP_CONFIG="$(mktemp /tmp/posixfs-live-smoke.XXXXXX.yaml)"
cp "$CONFIG" "$TMP_CONFIG"

cleanup() {
    if [[ -n "${PID:-}" ]]; then
        $SUDO kill -INT "$PID" 2>/dev/null || true
        wait "$PID" 2>/dev/null || true
    fi
    rm -f "$TMP_CONFIG"
}
trap cleanup EXIT

eval "$(python3 - "$TMP_CONFIG" "$MOUNT_NAME" <<'PY'
import os
import sys
import yaml

config_path = sys.argv[1]
requested_mount = sys.argv[2]

with open(config_path) as f:
    cfg = yaml.safe_load(f) or {}

defaults = cfg.get("defaults", {}) or {}
default_paths = defaults.get("paths", {}) or {}
default_meta = defaults.get("metadata", {}) or {}
default_source = defaults.get("source", {}) or {}
overlay_root = os.path.expanduser(default_paths.get("overlay_root") or "/mnt/posixfs")
backing_root = os.path.expanduser(default_paths.get("backing_root") or "/mnt/.posixfs")
cache_root = os.path.expanduser(default_paths.get("cache_root") or "/var/cache/posixfs")
backing_suffix = default_paths.get("backing_suffix") or "-backing"

mounts = cfg.get("mounts") or []
if not mounts:
    raise SystemExit("no mounts in config")

mount = None
if requested_mount:
    for m in mounts:
        if (m or {}).get("name") == requested_mount:
            mount = m
            break
else:
    mount = mounts[0]

if mount is None:
    raise SystemExit("requested mount not found")

name = mount.get("name") or ""
paths = mount.get("paths", {}) or {}
meta = mount.get("metadata", {}) or {}
source = mount.get("source", {}) or {}
overlay_path = os.path.expanduser(paths.get("overlay_path") or os.path.join(overlay_root, name))
backing_path = os.path.expanduser(paths.get("backing_path") or os.path.join(backing_root, name + backing_suffix))
cache_dir = os.path.expanduser(paths.get("cache_dir") or os.path.join(cache_root, name))
ownership = meta.get("ownership") or default_meta.get("ownership") or "mount_user"
print(f'export LIVE_MOUNT_NAME={name!s}')
print(f'export LIVE_OVERLAY_PATH={overlay_path!s}')
print(f'export LIVE_BACKING_PATH={backing_path!s}')
print(f'export LIVE_CACHE_DIR={cache_dir!s}')
print(f'export LIVE_OWNERSHIP={ownership!s}')
print(f'export LIVE_CONFIG_FILE={os.path.expanduser(source.get("config_file") or default_source.get("config_file") or "")!s}')
print(f'export LIVE_REMOTE={source.get("remote") or default_source.get("remote") or ""!s}')
print(f'export LIVE_DRIVE_ID={source.get("drive_id") or ""!s}')
PY
)"

if [[ -z "$LIVE_MOUNT_NAME" || -z "$LIVE_OVERLAY_PATH" || -z "$LIVE_CONFIG_FILE" || -z "$LIVE_REMOTE" || -z "$LIVE_DRIVE_ID" ]]; then
    echo "failed to resolve mount paths from config" >&2
    exit 1
fi

echo "Using mount: $LIVE_MOUNT_NAME"
echo "Overlay path: $LIVE_OVERLAY_PATH"
echo "Backing path: $LIVE_BACKING_PATH"
echo "Cache dir: $LIVE_CACHE_DIR"
echo "Ownership: $LIVE_OWNERSHIP"

$SUDO rm -rf "$(dirname "$LIVE_OVERLAY_PATH")" "$(dirname "$LIVE_BACKING_PATH")" "$LIVE_CACHE_DIR"
$SUDO mkdir -p "$(dirname "$LIVE_OVERLAY_PATH")" "$(dirname "$LIVE_BACKING_PATH")" "$LIVE_CACHE_DIR"
$SUDO fusermount3 -uz "$LIVE_OVERLAY_PATH" 2>/dev/null || true
$SUDO fusermount3 -uz "$LIVE_BACKING_PATH" 2>/dev/null || true

start_posixfs() {
    "$BINARY" --config "$TMP_CONFIG" &
    PID=$!
    local deadline=$(( $(date +%s) + 90 ))
    while true; do
        if findmnt "$LIVE_OVERLAY_PATH" >/dev/null 2>&1; then
            break
        fi
        if ! kill -0 "$PID" 2>/dev/null; then
            wait "$PID"
            echo "posixfs exited before mount became ready" >&2
            exit 1
        fi
        if [[ $(date +%s) -ge $deadline ]]; then
            echo "timed out waiting for $LIVE_OVERLAY_PATH to mount" >&2
            exit 1
        fi
        sleep 1
    done
}

restart_posixfs() {
    $SUDO kill -INT "$PID"
    wait "$PID"
    PID=""
    start_posixfs
}

wait_for_graph_item() {
    local dav_path="$1"
    local expect_mode="$2"
    local expect_uid="$3"
    local expect_gid="$4"
    local expect_type="$5"
    local expect_target="$6"
    python3 - "$LIVE_CONFIG_FILE" "$LIVE_REMOTE" "$LIVE_DRIVE_ID" "$dav_path" "$expect_mode" "$expect_uid" "$expect_gid" "$expect_type" "$expect_target" "$PERSIST_TIMEOUT" <<'PY'
import json
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

config_file, remote, drive_id, dav_path, expect_mode, expect_uid, expect_gid, expect_type, expect_target, timeout_s = sys.argv[1:]
timeout_s = int(timeout_s)

def read_access_token(config_file, remote):
    in_section = False
    with open(config_file) as f:
        for raw_line in f:
            line = raw_line.strip()
            if line == f"[{remote}]":
                in_section = True
                continue
            if in_section:
                if line.startswith("["):
                    break
                if line.startswith("token"):
                    _, value = line.split("=", 1)
                    return json.loads(value.strip())["access_token"]
    raise RuntimeError(f"no token found for remote [{remote}] in {config_file}")

def parse_description(desc):
    meta = {"uid": None, "gid": None, "mode": None, "type": "", "target": ""}
    if "[webdav]" not in desc:
        return meta
    body = desc.split("[webdav]", 1)[1].strip()
    for token in body.split():
        if token.startswith("uid="):
            meta["uid"] = token.split("=", 1)[1]
        elif token.startswith("gid="):
            meta["gid"] = token.split("=", 1)[1]
        elif token.startswith("mode="):
            meta["mode"] = token.split("=", 1)[1]
        elif token.startswith("type="):
            meta["type"] = token.split("=", 1)[1]
        elif token.startswith("target="):
            meta["target"] = body.split("target=", 1)[1]
            break
    return meta

def build_url(drive_id, dav_path):
    base = f"https://graph.microsoft.com/v1.0/drives/{drive_id}"
    if not dav_path:
        return base + "/root?$select=description"
    encoded = "/".join(urllib.parse.quote(part, safe="") for part in dav_path.split("/"))
    return base + f"/root:/{encoded}:?$select=description"

deadline = time.time() + timeout_s
last = None
while time.time() < deadline:
    token = read_access_token(config_file, remote)
    req = urllib.request.Request(build_url(drive_id, dav_path))
    req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            data = json.load(resp)
        meta = parse_description(data.get("description", ""))
        last = meta
        if expect_mode and meta["mode"] != expect_mode:
            time.sleep(3)
            continue
        if expect_uid and meta["uid"] != expect_uid:
            time.sleep(3)
            continue
        if expect_gid and meta["gid"] != expect_gid:
            time.sleep(3)
            continue
        if expect_type and meta["type"] != expect_type:
            time.sleep(3)
            continue
        if expect_target and meta["target"] != expect_target:
            time.sleep(3)
            continue
        print(json.dumps(meta))
        sys.exit(0)
    except urllib.error.HTTPError as exc:
        last = {"status": exc.code, "reason": exc.reason}
    except Exception as exc:
        last = {"error": str(exc)}
    time.sleep(3)

raise SystemExit(f"timed out waiting for Graph metadata on {dav_path}: {last}")
PY
}

wait_for_graph_absent() {
    local dav_path="$1"
    python3 - "$LIVE_CONFIG_FILE" "$LIVE_REMOTE" "$LIVE_DRIVE_ID" "$dav_path" "$PERSIST_TIMEOUT" <<'PY'
import json
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

config_file, remote, drive_id, dav_path, timeout_s = sys.argv[1:]
timeout_s = int(timeout_s)

def read_access_token(config_file, remote):
    in_section = False
    with open(config_file) as f:
        for raw_line in f:
            line = raw_line.strip()
            if line == f"[{remote}]":
                in_section = True
                continue
            if in_section:
                if line.startswith("["):
                    break
                if line.startswith("token"):
                    _, value = line.split("=", 1)
                    return json.loads(value.strip())["access_token"]
    raise RuntimeError(f"no token found for remote [{remote}] in {config_file}")

def build_url(drive_id, dav_path):
    base = f"https://graph.microsoft.com/v1.0/drives/{drive_id}"
    encoded = "/".join(urllib.parse.quote(part, safe="") for part in dav_path.split("/"))
    return base + f"/root:/{encoded}:?$select=id"

deadline = time.time() + timeout_s
last = None
while time.time() < deadline:
    token = read_access_token(config_file, remote)
    req = urllib.request.Request(build_url(drive_id, dav_path))
    req.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            last = {"status": resp.status}
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            sys.exit(0)
        last = {"status": exc.code, "reason": exc.reason}
    except Exception as exc:
        last = {"error": str(exc)}
    time.sleep(3)

raise SystemExit(f"timed out waiting for Graph delete on {dav_path}: {last}")
PY
}

toggle_log_level() {
    python3 - "$TMP_CONFIG" <<'PY'
import sys
import yaml

path = sys.argv[1]
with open(path) as f:
    cfg = yaml.safe_load(f) or {}

defaults = cfg.setdefault("defaults", {})
meta = defaults.setdefault("metadata", {})
meta["log_level"] = "debug" if meta.get("log_level") != "debug" else "info"

with open(path, "w") as f:
    yaml.safe_dump(cfg, f, sort_keys=False)
PY
}

start_posixfs

MNT="$LIVE_OVERLAY_PATH"
TESTDIR="$MNT/.posixfs-live-smoke-$(date +%s)"
NESTED="$TESTDIR/a/b/c"
TESTFILE="$NESTED/hello.txt"
RENAMED="$NESTED/hello-renamed.txt"
LINK="$NESTED/hello-link"
DAV_TESTDIR="${TESTDIR#$MNT/}"
DAV_RENAMED="${RENAMED#$MNT/}"
DAV_LINK="${LINK#$MNT/}"

echo "Creating nested directory tree"
$SUDO mkdir -p "$NESTED"
printf 'hello from live smoke\n' | $SUDO tee "$TESTFILE" >/dev/null
$SUDO chmod 600 "$TESTFILE"

if [[ "$LIVE_OWNERSHIP" == "preserve" ]]; then
    echo "Running chown test ($CHOWN_UID:$CHOWN_GID)"
    $SUDO chown "$CHOWN_UID:$CHOWN_GID" "$TESTFILE"
fi

$SUDO ln -s hello.txt "$LINK"
$SUDO mv "$TESTFILE" "$RENAMED"

echo "Initial state"
$SUDO stat -c 'dir  %n %F %a uid=%u gid=%g' "$TESTDIR"
$SUDO stat -c 'file %n %F %a uid=%u gid=%g size=%s' "$RENAMED"
printf 'link %s -> ' "$LINK"
$SUDO readlink "$LINK"

EXPECTED_UID=""
EXPECTED_GID=""
if [[ "$LIVE_OWNERSHIP" == "preserve" ]]; then
    EXPECTED_UID="$CHOWN_UID"
    EXPECTED_GID="$CHOWN_GID"
fi

echo "Waiting up to ${PERSIST_TIMEOUT}s for Graph metadata persistence"
wait_for_graph_item "$DAV_RENAMED" "600" "$EXPECTED_UID" "$EXPECTED_GID" "" ""
wait_for_graph_item "$DAV_LINK" "777" "" "" "symlink" "hello.txt"
if [[ "$FLUSH_WAIT" -gt 0 ]]; then
    sleep "$FLUSH_WAIT"
fi

echo "Restarting for persistence check"
restart_posixfs

echo "Verifying persisted nested state"
$SUDO stat -c 'file %n %F %a uid=%u gid=%g size=%s' "$RENAMED"
printf 'link %s -> ' "$LINK"
$SUDO readlink "$LINK"

MODE="$($SUDO stat -c '%a' "$RENAMED")"
if [[ "$MODE" != "600" ]]; then
    echo "expected mode 600 after restart, got $MODE" >&2
    exit 1
fi

if [[ "$LIVE_OWNERSHIP" == "preserve" ]]; then
    OWNER="$($SUDO stat -c '%u:%g' "$RENAMED")"
    if [[ "$OWNER" != "$CHOWN_UID:$CHOWN_GID" ]]; then
        echo "expected ownership $CHOWN_UID:$CHOWN_GID after restart, got $OWNER" >&2
        exit 1
    fi
fi

echo "Testing reload with config change after persistence is established"
toggle_log_level
$SUDO kill -HUP "$PID"
sleep 5
findmnt "$LIVE_OVERLAY_PATH" >/dev/null
$SUDO stat -c 'file %n %F %a uid=%u gid=%g size=%s' "$RENAMED"
printf 'link %s -> ' "$LINK"
$SUDO readlink "$LINK"

echo "Cleaning up"
$SUDO rm "$LINK"
$SUDO rm "$RENAMED"
$SUDO rmdir "$NESTED"
$SUDO rmdir "$(dirname "$NESTED")"
$SUDO rmdir "$(dirname "$(dirname "$NESTED")")"
$SUDO rmdir "$TESTDIR"

echo "Waiting up to ${PERSIST_TIMEOUT}s for Graph delete persistence"
wait_for_graph_absent "$DAV_LINK"
wait_for_graph_absent "$DAV_RENAMED"

echo "Restarting for cleanup persistence check"
restart_posixfs
if $SUDO test -e "$TESTDIR"; then
    echo "cleanup did not persist across restart" >&2
    exit 1
fi

echo "live smoke test passed"
