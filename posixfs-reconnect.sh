#!/bin/bash
# posixfs-reconnect.sh — reconnect LXC disk devices that use posixfs overlay mounts.
#
# Called by posixfs.service ExecStartPost after posixfs starts.
# Scans all running LXC containers for disk devices whose source is under the
# posixfs overlay_dir and re-adds them so the container gets the live FUSE mount
# instead of a stale reference from before posixfs restarted.

set -euo pipefail

OVERLAY_DIR="${1:-/mnt/cloud}"
LXC="$(command -v lxc || echo /snap/bin/lxc)"

# Count expected posixfs mounts from config (number of entries under mounts:).
expected=$(grep -c "^\s*- name:" /etc/posixfs/config.yaml 2>/dev/null || echo 1)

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

reconnected=0

# List all running containers.
while IFS= read -r ct; do
    [[ -z "$ct" ]] && continue

    # Dump all disk devices with source under OVERLAY_DIR for this container.
    device_yaml=$("$LXC" config device show "$ct" 2>/dev/null) || continue

    # Parse with Python: print "devname<TAB>source<TAB>path" for matching devices.
    while IFS=$'\t' read -r devname source path; do
        [[ -z "$devname" ]] && continue
        echo "[posixfs-reconnect] $ct: reconnecting '$devname' ($source → $path)"
        # Remove then add. If add fails, restore the device so nothing is lost.
        "$LXC" config device remove "$ct" "$devname" 2>/dev/null || true
        if "$LXC" config device add "$ct" "$devname" disk source="$source" path="$path"; then
            (( reconnected++ )) || true
        else
            echo "[posixfs-reconnect] WARNING: re-add failed for $ct:$devname — restoring"
            "$LXC" config device add "$ct" "$devname" disk source="$source" path="$path" 2>/dev/null || \
                echo "[posixfs-reconnect] ERROR: could not restore $ct:$devname — manual fix needed"
        fi
    done < <(echo "$device_yaml" | python3 -c "
import sys, yaml
overlay_dir = '$OVERLAY_DIR'
try:
    devs = yaml.safe_load(sys.stdin) or {}
    for name, cfg in devs.items():
        if not isinstance(cfg, dict): continue
        if cfg.get('type') != 'disk': continue
        src = cfg.get('source', '')
        pth = cfg.get('path', '')
        if src.startswith(overlay_dir) and pth:
            print(f'{name}\t{src}\t{pth}')
except Exception as e:
    print(f'parse error: {e}', file=sys.stderr)
")

done < <("$LXC" list --format csv -c n,s 2>/dev/null | awk -F',' '$2=="RUNNING"{print $1}')

echo "[posixfs-reconnect] done: $reconnected device(s) reconnected"
