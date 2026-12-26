# agsync

Sync coding agent sessions across devices through lightweight, privacy-preserving Git pointers — without exposing conversations in Git LFS.

`agsync` discovers relevant local sessions from **Claude Code CLI**, **Codex CLI**, and **Antigravity CLI**, stores encrypted/redacted snapshots on a tiny self-hosted Go + SQLite server, and attaches opaque references to your Git commits so you can pull and resume them on another machine.

## Why not Git LFS?

Git LFS grants blob read access to anyone who can clone the repository. `agsync` separates **Git pointers** from **session data**:

- **Private by default** — session contents live on your own API-key-protected server, not in the Git repository.
- **Opaque Git pointers** — commits only record an opaque ID (`Agsync-Session: ags_...@rev_...` or `.agsync/refs/<id>.json`), never prompts, titles, or usernames.
- **Offline-friendly hooks** — commits stay instant; sessions snapshot locally on commit and upload automatically on `git push`.
- **Safe by default** — automatic local secret redaction, optional client-side AES-256-GCM end-to-end encryption, and cross-machine workspace path remapping.

## Quickstart

### 1. Start the server

Set a secret `AGSYNC_API_KEY` and start the server with Docker Compose:

```bash
export AGSYNC_API_KEY="$(openssl rand -hex 32)"
docker compose up -d
```

### 2. Install & configure the client

Install the latest release on macOS or Linux:

```bash
curl -fsSL https://raw.githubusercontent.com/kklemon/agsync/master/install.sh | sh
```

On Windows, download the `.zip` archive from [GitHub Releases](https://github.com/kklemon/agsync/releases) (or build from source with `make install`).

Then authenticate with your server:

```bash
agsync login --server http://localhost:8080 --key "$AGSYNC_API_KEY"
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

## Documentation

- [Architecture & Security Model](docs/architecture.md)
- [Supported Agents & Restore Behavior](docs/agents.md)
- [Git Hooks & Pointer Modes](docs/hooks.md)
- [Self-Hosting Server & API Reference](docs/server.md)
- [Contributing](CONTRIBUTING.md)

## License

[MIT](LICENSE)
