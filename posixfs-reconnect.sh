#!/bin/bash
# posixfs-reconnect.sh — reconnect LXC disk devices that use posixfs overlay mounts.
#
# Called by posixfs.service ExecStartPost after posixfs starts.
# Scans all running LXC containers for disk devices whose source matches one of
# the configured overlay paths and re-adds them so the container gets the live
# FUSE mount instead of a stale reference from before posixfs restarted.

set -euo pipefail

CONFIG="${1:-/etc/posixfs/config.yaml}"
LXC="$(command -v lxc || echo /snap/bin/lxc)"

mapfile -t OVERLAY_PATHS < <(python3 - "$CONFIG" <<'PY'
import os
import sys
import yaml

config_path = sys.argv[1]

try:
    with open(config_path) as f:
        cfg = yaml.safe_load(f) or {}
except Exception as e:
    print(f"[posixfs-reconnect] WARNING: failed to read {config_path}: {e}", file=sys.stderr)
    sys.exit(0)

defaults = cfg.get("defaults", {}) or {}
default_paths = defaults.get("paths", {}) or {}
overlay_root = os.path.expanduser(default_paths.get("overlay_root") or "/mnt/posixfs")

for mount in cfg.get("mounts", []) or []:
    name = (mount or {}).get("name") or ""
    paths = (mount or {}).get("paths", {}) or {}
    overlay_path = paths.get("overlay_path")
    if overlay_path:
        print(os.path.expanduser(overlay_path))
    elif name:
        print(os.path.join(overlay_root, name))
PY
)

expected=${#OVERLAY_PATHS[@]}
if [[ "$expected" -eq 0 ]]; then
    echo "[posixfs-reconnect] WARNING: no overlay paths found in $CONFIG"
    exit 0
fi

# Wait until all configured mounts are active (max 60s).
deadline=$(( $(date +%s) + 60 ))
while true; do
    active=$(mount | grep -c "fuse.posixfs" || true)
    if [[ "$active" -ge "$expected" ]]; then
        break
    fi
    if [[ $(date +%s) -ge $deadline ]]; then
        echo "[posixfs-reconnect] WARNING: only $active/$expected posixfs mounts up after 60s, proceeding anyway"
        break
    fi
    sleep 1
done

matches_overlay_path() {
    local source="$1"
    local root
    for root in "${OVERLAY_PATHS[@]}"; do
        [[ -z "$root" ]] && continue
        if [[ "$source" == "$root" || "$source" == "$root/"* ]]; then
            return 0
        fi
    done
    return 1
}

reconnected=0

# List all running containers.
while IFS= read -r ct; do
    [[ -z "$ct" ]] && continue

    # Dump all disk devices for this container, then filter matching sources in shell.
    device_yaml=$("$LXC" config device show "$ct" 2>/dev/null) || continue

    while IFS=$'\t' read -r devname source path; do
        [[ -z "$devname" ]] && continue
        if ! matches_overlay_path "$source"; then
            continue
        fi
        echo "[posixfs-reconnect] $ct: reconnecting '$devname' ($source -> $path)"
        "$LXC" config device remove "$ct" "$devname" 2>/dev/null || true
        if "$LXC" config device add "$ct" "$devname" disk source="$source" path="$path"; then
            (( reconnected++ )) || true
        else
            echo "[posixfs-reconnect] WARNING: re-add failed for $ct:$devname — restoring"
            "$LXC" config device add "$ct" "$devname" disk source="$source" path="$path" 2>/dev/null || \
                echo "[posixfs-reconnect] ERROR: could not restore $ct:$devname — manual fix needed"
        fi
    done < <(echo "$device_yaml" | python3 -c '
import sys, yaml
try:
    devs = yaml.safe_load(sys.stdin) or {}
    for name, cfg in devs.items():
        if not isinstance(cfg, dict):
            continue
        if cfg.get("type") != "disk":
            continue
        src = cfg.get("source", "")
        pth = cfg.get("path", "")
        if src and pth:
            print(f"{name}\t{src}\t{pth}")
except Exception as e:
    print(f"parse error: {e}", file=sys.stderr)
')

done < <("$LXC" list --format csv -c n,s 2>/dev/null | awk -F',' '$2=="RUNNING"{print $1}')

echo "[posixfs-reconnect] done: $reconnected device(s) reconnected"
