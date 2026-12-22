# CodexFold

> [!IMPORTANT]
> CodexFold has moved to **[github.com/jstar0/codexfold](https://github.com/jstar0/codexfold)**. This repository is archived: new versions, issues and pull requests are there.

[![CI](https://github.com/samekind/codexfold/actions/workflows/ci.yml/badge.svg)](https://github.com/samekind/codexfold/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/samekind/codexfold?include_prereleases)](https://github.com/samekind/codexfold/releases)
[![License](https://img.shields.io/github/license/samekind/codexfold)](LICENSE)

English · [简体中文](README.zh-CN.md)

Codex keeps every session as a log, and the same instructions, files and tool output end up in log after log. CodexFold stores each repeated piece once and gives Codex every file back, byte for byte, at the path it already uses.

> CodexFold is an independent community project and is not affiliated with or endorsed by OpenAI.

## What it saves

On the maintainer's Mac, CodexFold stores the 3,111 sessions it has folded in 15.3 GB instead of 53.5 GB, 71% less. Everything in Codex's session folders, including files and copies that are not folded, comes to 76.4 GB and takes 30.1 GB of disk. Each session is counted once, even where Codex keeps a compressed or archived copy as well (December 23, 2026).

Codex already compresses sessions that have been idle for a week. CodexFold goes further because it also finds what different sessions have in common. For the same 3,280 idle sessions (November 2, 2026):

| | Size |
|---|---|
| Original logs | 52.1 GB |
| Compressed by Codex | 18.2 GB |
| Stored by CodexFold | 12.5 GB |

How much you save depends on how much your sessions repeat. Forks and subagents repeat the most.

## How it works

CodexFold runs a small filesystem on your machine and puts Codex's session folders on it. Codex reads and writes the same paths as before. In the background, files that have been left alone for an hour are split up, checked, and stored without the repeats.

- **A file is only bytes.** CodexFold never decides anything from a file's name, format or contents, or from Codex's database. A format it has never seen folds like any other, so a Codex update does not need a CodexFold update.
- **Every fold is proven before anything is removed.** The old copy goes only after the stored one has rebuilt the whole file with the same length and SHA-256.
- **Writes land exactly where Codex put them.** New turns are added next to the folded part, so opening an old session does not unfold it.
- **Everything stays on your machine.** No network calls, telemetry, uploads or model requests.

Opening a folded session takes about 2 ms, and its first 64 KiB about 1 ms more (sessions of 20–200 MB, measured on an M4 Pro Mac).

## Install

CodexFold is a preview. Keep a backup of `~/.codex` when you try it for the first time.

### Linux

Needs Go, FUSE3 and a systemd user session. Tested on Ubuntu 22.04 and Debian 12.

```bash
sudo apt install fuse3 libfuse3-dev gcc    # Fedora: fuse3 fuse3-devel gcc
CGO_ENABLED=1 go install -tags "fuse fuse3" github.com/samekind/codexfold/cmd/codexfold@main
```

Close Codex, then:

```bash
codexfold fs service install --apply --canonical-namespace
codexfold fs namespace activate --apply
```

### macOS

Needs macOS 27 and Xcode 27. Apple only lets members of the paid Apple Developer Program sign a filesystem extension, so building it yourself needs a paid account that Xcode is signed in to.

```bash
git clone https://github.com/samekind/codexfold && cd codexfold
./scripts/build-macos.sh
```

The script prints the install command. Run it. If macOS asks, turn on CodexFold in **System Settings > General > Login Items & Extensions**. Then close Codex and run:

```bash
"$HOME/Library/Application Support/CodexFold/codexfold" fs namespace activate --apply
```

The menu bar shows the state of the service, the space saved, and the folding settings.

### Windows

Needs [WinFsp](https://winfsp.dev), the WebView2 runtime and an NTFS drive. Follow the [Windows guide](docs/windows-preview.md); it also covers going back to ordinary folders.

### Without the mount

The analysis, fold and restore commands work on ordinary files on every platform. The latest prerelease has archives, or install it with Go:

```bash
go install github.com/samekind/codexfold/cmd/codexfold@v0.4.0-beta.4
```

See [using CodexFold without the mount](docs/command-line.md).

## Turn it off

Close Codex first. The first command writes every folded file back in full, so the disk needs room for the original size.

```bash
codexfold fs restore-all --apply
codexfold fs service stop --apply
codexfold fs namespace deactivate --apply
```

Your session folders are ordinary folders again. Paths Codex saved while CodexFold was on keep working.

## Fold other folders

CodexFold folds `sessions` and `archived_sessions`. If Codex starts using other folders in its home, list all of them in `~/.codex/.codexfold-roots.json`:

```json
{"roots": [{"name": "sessions"}, {"name": "archived_sessions", "archived": true}]}
```

## Known limits

- It is a preview on every platform. [Platform status](docs/platform-status.md) lists what has and has not been tested.
- There is no notarized macOS download yet.
- On Windows, the full desktop flow, reboots and power loss are untested, and sessions Codex has already compressed are not folded.
- The Codex app's storage page skips linked folders, so it does not count sessions while CodexFold is on.

## Documentation

[Changelog](CHANGELOG.md) · [Architecture](docs/design.md) · [Pack format](docs/pack-v3.md) · [Fold format](docs/fold-v1.md) · [Command line](docs/command-line.md) · [Platform status](docs/platform-status.md) · [Maintainer guide](docs/maintainer-guide.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)
