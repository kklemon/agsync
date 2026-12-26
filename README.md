# agsync

Sync coding agent sessions across devices through lightweight, privacy-preserving Git pointers — without exposing conversations in Git LFS.

`agsync` discovers relevant local sessions from **Claude Code CLI**, **Codex CLI**, and **Antigravity CLI**, stores encrypted/redacted snapshots on a tiny self-hosted Go + SQLite server, and attaches opaque references to your Git commits so you can pull and resume them on another machine.

## Why not Git LFS?

Git LFS grants blob read access to anyone who can clone the repository. `agsync` separates **Git pointers** from **session data**:

- **Private by default** — every synced session belongs to its creator and is only accessible with their API key (unless explicitly shared via `agsync share`).
- **Opaque Git pointers** — commits only record an opaque ID (`Agsync-Session: ags_...@rev_...` or `.agsync/refs/<id>.json`), never prompts, titles, or usernames.
- **Offline-friendly hooks** — commits stay instant; sessions snapshot locally on commit and upload automatically on `git push`.
- **Safe by default** — automatic local secret redaction, optional client-side AES-256-GCM end-to-end encryption, and cross-machine workspace path remapping.

## Quickstart

### 1. Start the server & create an API key

```bash
docker compose up -d

docker compose exec agsync-server agsync-server user create alice
docker compose exec agsync-server agsync-server key create alice --label laptop
```

### 2. Install & configure the client

Download the latest release from [GitHub Releases](https://github.com/kklemon/agsync/releases):

```bash
# macOS / Linux (set OS=darwin|linux and ARCH=arm64|amd64)
VERSION=v0.1.0 OS=darwin ARCH=arm64
tmp=$(mktemp -d)
curl -fL "https://github.com/kklemon/agsync/releases/download/${VERSION}/agsync_${VERSION}_${OS}_${ARCH}.tar.gz" | tar -xz -C "$tmp"
sudo mv "$tmp/agsync" /usr/local/bin/agsync && rm -rf "$tmp"
```

On Windows, download `agsync_<version>_windows_<arch>.zip` from [Releases](https://github.com/kklemon/agsync/releases) and add `agsync.exe` to your `PATH` (or install from source with `make install`).

Then authenticate with your server:

```bash
agsync login --server http://localhost:8080 --key ags_live_...
# Optional: add --encryption-key "<passphrase>" for zero-knowledge client-side E2EE
```

### 3. Enable in a Git repository

```bash
cd /path/to/your-repo
agsync init
```

Now commit and push as usual:

```bash
git commit -m "feat: add parser"
git push
```

On another machine, clone or pull the repo and restore your sessions:

```bash
git pull
agsync pull
```

## Common Commands

| Command | Description |
| :--- | :--- |
| `agsync discover` | List local Claude Code, Codex, and Antigravity sessions for this repo |
| `agsync push [--all]` | Flush queued sessions (or snapshot & push all local sessions) |
| `agsync pull` | Resolve repo pointers and restore accessible sessions into local agents |
| `agsync list [--remote]` | Show pointers in this repo or sessions stored on the server |
| `agsync view <ref>` | Read a synced session's normalized transcript in the terminal |
| `agsync share <ref> --user <u>` | Explicitly share a private session with another user on your server |

## Documentation

- [Architecture & Security Model](docs/architecture.md)
- [Supported Agents & Restore Behavior](docs/agents.md)
- [Git Hooks & Pointer Modes](docs/hooks.md)
- [Self-Hosting Server & API Reference](docs/server.md)
- [Contributing](CONTRIBUTING.md)

## License

[MIT](LICENSE)
