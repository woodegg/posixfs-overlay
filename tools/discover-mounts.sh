#!/bin/bash
# Wrapper for discover-mounts.py cron job.
# Updates /etc/posixfs/config.yaml if shares changed, then signals posixfs to reload.
set -euo pipefail

CONFIG=/etc/posixfs/config.yaml
TOOL=/opt/posixfs/tools/discover-mounts.py
STAMP=$(date '+%Y-%m-%d %H:%M:%S')

output=$(python3 "$TOOL" --config "$CONFIG" -o "$CONFIG" 2>&1)
rc=$?

if [ $rc -ne 0 ]; then
    echo "[$STAMP] ERROR: discover-mounts failed (rc=$rc): $output"
    exit 1
fi

if echo "$output" | grep -q "No changes"; then
    # Quiet — no log on no-change to avoid spam
    :
elif echo "$output" | grep -q "Written to"; then
    echo "[$STAMP] Config updated — sending SIGHUP to posixfs"
    echo "$output" | grep -vE '^(Loading|Getting|Querying)' | sed 's/^/  /'
    systemctl reload posixfs 2>&1 || echo "[$STAMP] WARNING: posixfs reload failed"
else
    echo "[$STAMP] $output"
fi
