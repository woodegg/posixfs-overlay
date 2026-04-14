#!/usr/bin/env python3
"""
Discover OneDrive shared folders and generate a proposed posixfs config.yaml.

Reads:
  - Current config.yaml → template (rclone args, metadata settings, uid/gid, CloudDrive mount)
  - gateway/config.json → email → sandbox mapping
  - Graph API sharedWithMe → discovered personal drive IDs

Outputs:
  - Proposed config.yaml to stdout

Usage:
  python3 discover-mounts.py --config /etc/posixfs/config.yaml --gateway-config /path/to/config.json
  python3 discover-mounts.py --config /etc/posixfs/config.yaml --gateway-config /path/to/config.json --dry-run
"""

import argparse
import configparser
import io
import json
import os
import re
import sys
import urllib.request
import urllib.error

def load_posixfs_config(path):
    """Load current config.yaml as raw text and parse key fields."""
    with open(path) as f:
        content = f.read()

    # Simple YAML parsing for the fields we need (avoid yaml dependency)
    config = {
        "raw": content,
        "rclone": {},
        "metadata": {},
        "mounts": [],
    }

    # Extract rclone section
    rclone_match = re.search(r'^rclone:\s*\n((?:[ \t]+.*\n)*)', content, re.MULTILINE)
    if rclone_match:
        config["rclone"]["raw"] = rclone_match.group(0).rstrip("\n")

    # Extract metadata section
    meta_match = re.search(r'^metadata:\s*\n((?:[ \t]+.*\n)*)', content, re.MULTILINE)
    if meta_match:
        config["metadata"]["raw"] = meta_match.group(0).rstrip("\n")

    # Extract mounts
    mount_blocks = re.findall(
        r'- name:\s*(\S+)\s*\n\s*drive_id:\s*(\S+)\s*\n\s*path:\s*"?([^"\n]*)"?\s*\n\s*default_uid:\s*(\d+)\s*\n\s*default_gid:\s*(\d+)',
        content
    )
    for name, drive_id, path, uid, gid in mount_blocks:
        config["mounts"].append({
            "name": name,
            "drive_id": drive_id,
            "path": path.strip('"'),
            "default_uid": int(uid),
            "default_gid": int(gid),
        })

    return config


def load_gateway_config(path=None, container="core-extra1-zerotrust-gw", remote_path="/opt/gateway/config.json"):
    """Load gateway config.json → email → sandbox mapping.

    If path is provided, reads from local file.
    Otherwise, auto-pulls from the gateway container via lxc.
    """
    if path:
        with open(path) as f:
            data = json.load(f)
    else:
        import subprocess
        print(f"Pulling config.json from {container}:{remote_path}...", file=sys.stderr)
        result = subprocess.run(
            ["lxc", "exec", container, "--", "cat", remote_path],
            capture_output=True, text=True
        )
        if result.returncode != 0:
            raise RuntimeError(f"Failed to pull config.json: {result.stderr.strip()}")
        data = json.loads(result.stdout)

    # backends: { email: [sandbox-name, ...] }
    # Build sandbox → owner email mapping (first email that lists the sandbox as primary)
    sandbox_to_email = {}
    for email, sandboxes in data.get("backends", {}).items():
        for sb in sandboxes:
            # Strip "core-extra1-" prefix to get just "sandbox01" etc.
            short = sb.replace("core-extra1-", "")
            if short not in sandbox_to_email:
                sandbox_to_email[short] = email.lower()

    return sandbox_to_email


def get_access_token(rclone_conf_path, remote_name):
    """Extract and return the current access token from rclone config."""
    cp = configparser.ConfigParser()
    with open(rclone_conf_path) as f:
        cp.read_string(f.read())

    token_str = cp[remote_name]["token"]
    token = json.loads(token_str)
    return token["access_token"]


def query_shared_with_me(access_token):
    """Call Graph API sharedWithMe and return list of {email, drive_id, item_id, name}."""
    req = urllib.request.Request(
        "https://graph.microsoft.com/v1.0/me/drive/sharedWithMe"
        "?$select=name,remoteItem,createdBy",
        headers={"Authorization": f"Bearer {access_token}"}
    )
    resp = urllib.request.urlopen(req)
    data = json.loads(resp.read())

    results = []
    for item in data.get("value", []):
        remote = item.get("remoteItem", {})
        parent_ref = remote.get("parentReference", {})
        created_by = item.get("createdBy", {}).get("user", {})
        email = created_by.get("email", "").lower()
        if not email:
            email = created_by.get("displayName", "unknown").lower()

        results.append({
            "name": item.get("name", ""),
            "email": email,
            "drive_id": parent_ref.get("driveId", ""),
            "item_id": remote.get("id", ""),
        })

    return results


def find_cloud_drive(mounts):
    """Find the CloudDrive mount (sandbox-user-storage) from existing config."""
    for m in mounts:
        if "user-storage" in m["name"] or "cloud" in m["name"].lower():
            return m
    return None


def verify_mounts(sandbox_to_email, shared_items, cloud_drive_mount):
    """Verify proposed mounts to catch potential mismount issues. Returns (ok, warnings)."""
    warnings = []

    email_to_share = {}
    for item in shared_items:
        email = item["email"]
        if email not in email_to_share:
            email_to_share[email] = item

    cloud_drive_id = cloud_drive_mount["drive_id"] if cloud_drive_mount else None

    # Check 1: personal drive_id must not equal CloudDrive drive_id
    for sb, email in sandbox_to_email.items():
        share = email_to_share.get(email)
        if share and cloud_drive_id and share["drive_id"] == cloud_drive_id:
            warnings.append(f"MISMOUNT {sb}: personal drive_id {share['drive_id']} equals CloudDrive drive_id — {email} may have shared the wrong folder")

    # Check 2: same drive_id assigned to sandboxes with different owners
    driveid_to_owners = {}
    for sb, email in sandbox_to_email.items():
        share = email_to_share.get(email)
        if share:
            did = share["drive_id"]
            driveid_to_owners.setdefault(did, set()).add(email)
    for did, owners in driveid_to_owners.items():
        if len(owners) > 1:
            warnings.append(f"SHARED drive_id {did} is used by multiple owners: {', '.join(sorted(owners))} — verify this is intentional")

    # Check 3: one email shares multiple folders (ambiguous which to mount)
    email_shares = {}
    for item in shared_items:
        email_shares.setdefault(item["email"], []).append(item)
    for email, shares in email_shares.items():
        if len(shares) > 1:
            folders = ", ".join(f"'{s['name']}' (drive={s['drive_id']})" for s in shares)
            warnings.append(f"AMBIGUOUS {email}: shared {len(shares)} folders: {folders} — using first one")

    # Check 4: duplicate mount names
    mount_names = []
    if cloud_drive_mount:
        mount_names.append(cloud_drive_mount["name"])
    for sb, email in sandbox_to_email.items():
        if email_to_share.get(email):
            mount_names.append(sb)
    seen = set()
    for name in mount_names:
        if name in seen:
            warnings.append(f"DUPLICATE mount name: {name}")
        seen.add(name)

    return len(warnings) == 0, warnings


def generate_config(posixfs_config, sandbox_to_email, shared_items, cloud_drive_mount):
    """Generate proposed config.yaml."""

    # Build email → shared item lookup
    email_to_share = {}
    for item in shared_items:
        email = item["email"]
        if email not in email_to_share:
            email_to_share[email] = item

    # Get all sandbox names from gateway config, sorted
    all_sandboxes = sorted(sandbox_to_email.keys(), key=lambda s: (
        int(re.search(r'\d+', s).group()) if re.search(r'\d+', s) else 0
    ))

    # Build existing mount lookup for preserving paths
    existing = {m["name"]: m for m in posixfs_config["mounts"]}

    # Default uid/gid from existing mounts
    default_uid = 1001001
    default_gid = 1001001
    if posixfs_config["mounts"]:
        default_uid = posixfs_config["mounts"][0]["default_uid"]
        default_gid = posixfs_config["mounts"][0]["default_gid"]

    lines = []

    # Rclone section (from template)
    lines.append(posixfs_config["rclone"]["raw"])
    lines.append("")

    # Metadata section (from template)
    lines.append(posixfs_config["metadata"]["raw"])
    lines.append("")

    # Mounts section
    lines.append("mounts:")

    # CloudDrive — single mount shared by all sandboxes (each sandbox
    # accesses a subfolder via LXC disk device, not a separate posixfs mount)
    if cloud_drive_mount:
        lines.append(f"  # ── Shared CloudDrive (single mount, all sandboxes) ──")
        lines.append(f"  - name: {cloud_drive_mount['name']}")
        lines.append(f"    drive_id: {cloud_drive_mount['drive_id']}")
        lines.append(f'    path: "{cloud_drive_mount["path"]}"')
        lines.append(f"    default_uid: {default_uid}")
        lines.append(f"    default_gid: {default_gid}")
        lines.append("")

    # Personal mounts
    lines.append(f"  # ── Personal drives (per-sandbox owner) ──")
    for sb in all_sandboxes:
        email = sandbox_to_email.get(sb, "")
        share = email_to_share.get(email)
        existing_mount = existing.get(sb, {})

        if share:
            path = existing_mount.get("path", "")
            lines.append(f"  - name: {sb}")
            lines.append(f"    drive_id: {share['drive_id']}")
            lines.append(f'    path: "{path}"')
            lines.append(f"    default_uid: {default_uid}")
            lines.append(f"    default_gid: {default_gid}")
            lines.append(f"    # owner: {email} (shared: {share['name']})")
            lines.append("")
        else:
            lines.append(f"  # {sb}: no share found for {email or '(no owner)'}")
            lines.append("")

    return "\n".join(lines)


def main():
    parser = argparse.ArgumentParser(description="Discover OneDrive shares and generate posixfs config.yaml")
    parser.add_argument("--config", default="/etc/posixfs/config.yaml", help="Current posixfs config.yaml")
    parser.add_argument("--gateway-config", default=None, help="Gateway config.json (auto-pulled from container if omitted)")
    parser.add_argument("--rclone-conf", default="/etc/rclone/rclone.conf", help="rclone config file")
    parser.add_argument("--remote", default="system.xarbi.de", help="rclone remote name for service account")
    parser.add_argument("--dry-run", action="store_true", help="Only show discovered shares, don't generate config")
    parser.add_argument("-o", "--output", default=None, help="Write config to file (skip if no changes)")
    args = parser.parse_args()

    # Load configs
    print("Loading posixfs config...", file=sys.stderr)
    posixfs_config = load_posixfs_config(args.config)

    print("Loading gateway config...", file=sys.stderr)
    sandbox_to_email = load_gateway_config(args.gateway_config)

    # Get access token and query shared items
    print("Getting access token...", file=sys.stderr)
    access_token = get_access_token(args.rclone_conf, args.remote)

    print("Querying Graph API sharedWithMe...", file=sys.stderr)
    try:
        shared_items = query_shared_with_me(access_token)
    except urllib.error.HTTPError as e:
        body = e.read().decode()
        print(f"Graph API error {e.code}: {body[:500]}", file=sys.stderr)
        sys.exit(1)

    # Display discoveries
    print(f"\nDiscovered {len(shared_items)} shared item(s):", file=sys.stderr)
    for item in shared_items:
        print(f"  {item['email']:40s} → drive_id={item['drive_id']}  folder={item['name']}", file=sys.stderr)

    print(f"\nSandbox → owner mapping ({len(sandbox_to_email)} sandboxes):", file=sys.stderr)
    for sb in sorted(sandbox_to_email.keys()):
        email = sandbox_to_email[sb]
        has_share = any(s["email"] == email for s in shared_items)
        status = "✓ share found" if has_share else "✗ no share"
        print(f"  {sb:20s} → {email:40s} {status}", file=sys.stderr)

    if args.dry_run:
        return

    # Find CloudDrive mount from existing config
    cloud_drive = find_cloud_drive(posixfs_config["mounts"])
    if cloud_drive:
        print(f"\nCloudDrive: drive_id={cloud_drive['drive_id']} (from {cloud_drive['name']})", file=sys.stderr)
    else:
        print("\nWARNING: No CloudDrive mount found in existing config", file=sys.stderr)

    # Verify — catch mismount before generating
    print("\nVerifying mounts...", file=sys.stderr)
    ok, warnings = verify_mounts(sandbox_to_email, shared_items, cloud_drive)
    if warnings:
        for w in warnings:
            print(f"  ⚠ {w}", file=sys.stderr)
        print(f"\n{len(warnings)} warning(s) — review before applying!\n", file=sys.stderr)
    else:
        print("  ✓ All checks passed\n", file=sys.stderr)

    # Generate proposed config
    output = generate_config(posixfs_config, sandbox_to_email, shared_items, cloud_drive)

    # Write to file or stdout
    if args.output:
        # Compare with existing file — skip write if no changes
        existing_content = None
        if os.path.exists(args.output):
            with open(args.output) as f:
                existing_content = f.read()
        if existing_content is not None and existing_content.rstrip("\n") == output.rstrip("\n"):
            print(f"No changes — {args.output} is up to date", file=sys.stderr)
        else:
            with open(args.output, "w") as f:
                f.write(output)
                if not output.endswith("\n"):
                    f.write("\n")
            print(f"Written to {args.output}", file=sys.stderr)
    else:
        print("--- Proposed config.yaml ---\n", file=sys.stderr)
        print(output)


if __name__ == "__main__":
    main()
