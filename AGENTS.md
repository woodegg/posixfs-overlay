# Repository Guidelines

## Project Structure & Module Organization
This repository is a single-binary Go daemon for a POSIX metadata overlay on top of `rclone` OneDrive mounts. Core runtime code lives at the repo root: `main.go` starts the daemon, `manager.go` coordinates multi-mount lifecycle, `mount.go` and `overlay.go` implement mount behavior, `graph.go` handles Microsoft Graph metadata sync, and `config.go` parses `config.yaml`. Operational assets also live at the root: `config.yaml.example`, `rclone.conf.example`, `posixfs.service`, and `posixfs-reconnect.sh`. Supporting automation is under `tools/`, and design notes live in `docs/`.

## Build, Test, and Development Commands
Use standard Go tooling from the repository root:

- `go build -o posixfs .` builds the daemon binary.
- `go test ./...` runs all Go tests; currently this is primarily a compile check because there are no `*_test.go` files yet.
- `gofmt -w *.go` formats all top-level Go sources before review.
- `python3 tools/discover-mounts.py --help` inspects the OneDrive discovery helper.

For local operational checks, validate example-driven config changes against `README.md`, `config.yaml.example`, and `posixfs.service`.

## Coding Style & Naming Conventions
Follow normal Go conventions: tabs for indentation, `gofmt` formatting, mixedCaps for exported identifiers, and short lowercase names for package-local helpers. Keep files in `package main`; this repo is intentionally flat rather than split into subpackages. Prefer descriptive mount- and path-related names such as `BackingPath`, `OverlayPath`, and `MountCacheDir`. Shell scripts should stay POSIX-friendly with clear uppercase env/config variables.

## Testing Guidelines
Add table-driven `*_test.go` files next to the code they cover. Focus first on config parsing/validation and metadata path handling, where behavior is deterministic without requiring live FUSE, `rclone`, or OneDrive access. Before opening a PR, at minimum run `go test ./...` and `go build -o posixfs .`.

## Commit & Pull Request Guidelines
Git history is minimal and uses short, imperative subjects such as `Initial import...` and `Add original OneDrive design plan document`. Keep commit titles concise, capitalized, and action-oriented. PRs should include the operational impact, any config or systemd changes, manual verification steps, and journal snippets or screenshots only when they clarify runtime behavior.

## Security & Configuration Tips
Do not commit real OAuth tokens, production `rclone.conf`, or populated `/etc/posixfs/config.yaml` files. Treat the example config files as templates only, and document any new required permissions or host paths in `README.md`.
