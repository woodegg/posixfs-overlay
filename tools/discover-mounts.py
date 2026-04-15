#!/usr/bin/env python3
"""
Discover OneDrive shared folders and generate a proposed posixfs config.yaml.

Reads:
  - Current config.yaml -> defaults and existing mount overrides
  - gateway/config.json -> email -> sandbox mapping
  - Graph API sharedWithMe -> discovered personal drive IDs

Outputs:
  - Proposed config.yaml to stdout or a target file

Usage:
  python3 discover-mounts.py --config /etc/posixfs/config.yaml --gateway-config /path/to/config.json
  python3 discover-mounts.py --config /etc/posixfs/config.yaml --gateway-config /path/to/config.json --dry-run
"""

import argparse
import configparser
import copy
import json
import os
import re
import sys
import urllib.error
import urllib.request

import yaml


def load_posixfs_config(path):
    """Load current config.yaml."""
    with open(path) as f:
        return yaml.safe_load(f) or {}


def load_gateway_config(path=None, container="core-extra1-zerotrust-gw", remote_path="/opt/gateway/config.json"):
    """Load gateway config.json -> email -> sandbox mapping."""
    if path:
        with open(path) as f:
            data = json.load(f)
    else:
        import subprocess

        print(f"Pulling config.json from {container}:{remote_path}...", file=sys.stderr)
        result = subprocess.run(
            ["lxc", "exec", container, "--", "cat", remote_path],
            capture_output=True,
            text=True,
        )
        if result.returncode != 0:
            raise RuntimeError(f"Failed to pull config.json: {result.stderr.strip()}")
        data = json.loads(result.stdout)

    sandbox_to_email = {}
    for email, sandboxes in data.get("backends", {}).items():
        for sandbox in sandboxes:
            short = sandbox.replace("core-extra1-", "")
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
        headers={"Authorization": f"Bearer {access_token}"},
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

        results.append(
            {
                "name": item.get("name", ""),
                "email": email,
                "drive_id": parent_ref.get("driveId", ""),
                "item_id": remote.get("id", ""),
            }
        )

    return results


def mount_source(mount):
    src = (mount or {}).get("source", {}) or {}
    return src if isinstance(src, dict) else {}


def mount_metadata(mount):
    meta = (mount or {}).get("metadata", {}) or {}
    return meta if isinstance(meta, dict) else {}


def find_cloud_drive(mounts):
    """Find the CloudDrive-style shared mount from existing config."""
    for mount in mounts:
        name = (mount or {}).get("name", "")
        if "user-storage" in name or "cloud" in name.lower():
            return mount
    return None


def verify_mounts(sandbox_to_email, shared_items, cloud_drive_mount):
    """Verify proposed mounts to catch potential mismount issues. Returns (ok, warnings)."""
    warnings = []

    email_to_share = {}
    for item in shared_items:
        email = item["email"]
        if email not in email_to_share:
            email_to_share[email] = item

    cloud_drive_id = mount_source(cloud_drive_mount).get("drive_id") if cloud_drive_mount else None

    for sandbox, email in sandbox_to_email.items():
        share = email_to_share.get(email)
        if share and cloud_drive_id and share["drive_id"] == cloud_drive_id:
            warnings.append(
                f"MISMOUNT {sandbox}: personal drive_id {share['drive_id']} equals CloudDrive drive_id — {email} may have shared the wrong folder"
            )

    driveid_to_owners = {}
    for sandbox, email in sandbox_to_email.items():
        share = email_to_share.get(email)
        if share:
            driveid_to_owners.setdefault(share["drive_id"], set()).add(email)
    for drive_id, owners in driveid_to_owners.items():
        if len(owners) > 1:
            warnings.append(
                f"SHARED drive_id {drive_id} is used by multiple owners: {', '.join(sorted(owners))} — verify this is intentional"
            )

    email_shares = {}
    for item in shared_items:
        email_shares.setdefault(item["email"], []).append(item)
    for email, shares in email_shares.items():
        if len(shares) > 1:
            folders = ", ".join(f"'{s['name']}' (drive={s['drive_id']})" for s in shares)
            warnings.append(f"AMBIGUOUS {email}: shared {len(shares)} folders: {folders} — using first one")

    mount_names = []
    if cloud_drive_mount:
        mount_names.append(cloud_drive_mount["name"])
    for sandbox, email in sandbox_to_email.items():
        if email_to_share.get(email):
            mount_names.append(sandbox)
    seen = set()
    for name in mount_names:
        if name in seen:
            warnings.append(f"DUPLICATE mount name: {name}")
        seen.add(name)

    return len(warnings) == 0, warnings


def sort_sandboxes(sandbox_names):
    return sorted(
        sandbox_names,
        key=lambda value: int(re.search(r"\d+", value).group()) if re.search(r"\d+", value) else 0,
    )


def generate_config(posixfs_config, sandbox_to_email, shared_items, cloud_drive_mount):
    """Generate proposed config.yaml using the new mount-first schema."""
    email_to_share = {}
    for item in shared_items:
        email = item["email"]
        if email not in email_to_share:
            email_to_share[email] = item

    existing_mounts = {
        mount.get("name"): copy.deepcopy(mount)
        for mount in posixfs_config.get("mounts", []) or []
        if isinstance(mount, dict) and mount.get("name")
    }

    output = {
        "version": posixfs_config.get("version", 2) or 2,
        "defaults": copy.deepcopy(posixfs_config.get("defaults", {}) or {}),
        "mounts": [],
    }

    if cloud_drive_mount:
        output["mounts"].append(copy.deepcopy(cloud_drive_mount))

    for sandbox in sort_sandboxes(sandbox_to_email.keys()):
        email = sandbox_to_email.get(sandbox, "")
        share = email_to_share.get(email)
        if not share:
            continue

        mount = copy.deepcopy(existing_mounts.get(sandbox, {"name": sandbox, "source": {}}))
        mount["name"] = sandbox
        source = mount.setdefault("source", {})
        if not isinstance(source, dict):
            source = {}
            mount["source"] = source

        source["drive_id"] = share["drive_id"]
        source["path"] = source.get("path", "")

        output["mounts"].append(mount)

    return yaml.safe_dump(output, sort_keys=False, default_flow_style=False)


def first_mount_source_field(cfg, field):
    for mount in cfg.get("mounts", []) or []:
        value = mount_source(mount).get(field)
        if value:
            return value
    return None


def main():
    parser = argparse.ArgumentParser(description="Discover OneDrive shares and generate posixfs config.yaml")
    parser.add_argument("--config", default="/etc/posixfs/config.yaml", help="Current posixfs config.yaml")
    parser.add_argument("--gateway-config", default=None, help="Gateway config.json (auto-pulled from container if omitted)")
    parser.add_argument("--rclone-conf", default=None, help="rclone config file (defaults to config defaults/source.config_file)")
    parser.add_argument("--remote", default=None, help="rclone remote name (defaults to config defaults/source.remote)")
    parser.add_argument("--dry-run", action="store_true", help="Only show discovered shares, don't generate config")
    parser.add_argument("-o", "--output", default=None, help="Write config to file (skip if no changes)")
    args = parser.parse_args()

    print("Loading posixfs config...", file=sys.stderr)
    posixfs_config = load_posixfs_config(args.config)

    print("Loading gateway config...", file=sys.stderr)
    sandbox_to_email = load_gateway_config(args.gateway_config)

    defaults_source = ((posixfs_config.get("defaults", {}) or {}).get("source", {}) or {})
    rclone_conf = (
        args.rclone_conf
        or defaults_source.get("config_file")
        or first_mount_source_field(posixfs_config, "config_file")
        or "/etc/rclone/rclone.conf"
    )
    remote = (
        args.remote
        or defaults_source.get("remote")
        or first_mount_source_field(posixfs_config, "remote")
        or "onedrive"
    )

    print("Getting access token...", file=sys.stderr)
    access_token = get_access_token(rclone_conf, remote)

    print("Querying Graph API sharedWithMe...", file=sys.stderr)
    try:
        shared_items = query_shared_with_me(access_token)
    except urllib.error.HTTPError as e:
        body = e.read().decode()
        print(f"Graph API error {e.code}: {body[:500]}", file=sys.stderr)
        sys.exit(1)

    print(f"\nDiscovered {len(shared_items)} shared item(s):", file=sys.stderr)
    for item in shared_items:
        print(f"  {item['email']:40s} -> drive_id={item['drive_id']}  folder={item['name']}", file=sys.stderr)

    print(f"\nSandbox -> owner mapping ({len(sandbox_to_email)} sandboxes):", file=sys.stderr)
    for sandbox in sorted(sandbox_to_email.keys()):
        email = sandbox_to_email[sandbox]
        has_share = any(s["email"] == email for s in shared_items)
        status = "✓ share found" if has_share else "✗ no share"
        print(f"  {sandbox:20s} -> {email:40s} {status}", file=sys.stderr)

    if args.dry_run:
        return

    cloud_drive = find_cloud_drive(posixfs_config.get("mounts", []) or [])
    if cloud_drive:
        print(
            f"\nCloudDrive: drive_id={mount_source(cloud_drive).get('drive_id', '')} (from {cloud_drive.get('name', '')})",
            file=sys.stderr,
        )
    else:
        print("\nWARNING: No CloudDrive mount found in existing config", file=sys.stderr)

    print("\nVerifying mounts...", file=sys.stderr)
    ok, warnings = verify_mounts(sandbox_to_email, shared_items, cloud_drive)
    if warnings:
        for warning in warnings:
            print(f"  ⚠ {warning}", file=sys.stderr)
        print(f"\n{len(warnings)} warning(s) — review before applying!\n", file=sys.stderr)
    else:
        print("  ✓ All checks passed\n", file=sys.stderr)

    output = generate_config(posixfs_config, sandbox_to_email, shared_items, cloud_drive)

    if args.output:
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
