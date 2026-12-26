# agsync

> Sync coding agent sessions across devices via private, opaque Git pointers and a self-hosted Go + SQLite server.

## Now
Initial open-source MVP implemented and committed; ready for self-hosting via Docker Compose and publishing.

## Recently done
- Simplified server authentication to a fixed `AGSYNC_API_KEY` environment variable (removed user/key management and sharing grants for a leaner MVP).
- Added POSIX `install.sh` one-line installer for macOS/Linux GitHub Releases.
- Added GitHub Actions CI/CD workflows publishing multi-arch `agsync-server` images to GHCR (`ghcr.io/kklemon/agsync-server`) and cross-platform client/server binaries to GitHub Releases.
- Implemented Go client CLI (`agsync`), pluggable adapters (Claude Code, Codex, Antigravity), and Go + SQLite server (`agsync-server`).

## Next up
- Add incremental delta/chunked uploads for very large multi-commit sessions.
- Multi-user / per-session sharing ACLs if team sync is needed later.
- Expand adapter coverage (e.g. OpenCode, Aider, Cursor) and optional interactive TUI picker for `agsync pull`/`view`.

## Context
- Pure-Go build (`CGO_ENABLED=0`) using `modernc.org/sqlite` keeps both client and server single-binary and cross-compilable with minimal dependencies.
- Git repositories store only opaque session pointers (`Agsync-Session: ags_...@rev_...` or `.agsync/refs/<id>.json`), keeping transcripts private by default unlike Git LFS.
