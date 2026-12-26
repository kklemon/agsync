# agsync

> Sync coding agent sessions across devices via private, opaque Git pointers and a self-hosted Go + SQLite server.

## Now
Initial open-source MVP implemented and committed; ready for self-hosting via Docker Compose and publishing.

## Recently done
- Added GitHub Actions CI/CD workflows publishing multi-arch `agsync-server` images to GHCR (`ghcr.io/kklemon/agsync-server`) and cross-platform client/server binaries to GitHub Releases.
- Implemented Go client CLI (`agsync`) with Git hook automation (`pre-commit`, `prepare-commit-msg`, `post-commit`, `pre-push`), local outbox spool, and `trailer`/`file` pointer modes.
- Implemented pluggable coding agent adapters for Claude Code CLI, Codex CLI, and Antigravity CLI (including live read-only SQLite `VACUUM INTO` snapshotting and workspace path remapping).
- Implemented Go self-hosted server (`agsync-server`) backed by pure-Go SQLite (`modernc.org/sqlite`), hashed API key authentication, private-by-default session ACLs, and content-addressed blob storage.
- Added local secret redaction, optional client-side AES-256-GCM E2EE (`AGSE1`), Dockerfile, `docker-compose.yml`, and open-source documentation (`README.md`, `docs/`, `CONTRIBUTING.md`).

## Next up
- Add incremental delta/chunked uploads for very large multi-commit sessions.
- Expand adapter coverage (e.g. OpenCode, Aider, Cursor) and optional interactive TUI picker for `agsync pull`/`view`.

## Context
- Pure-Go build (`CGO_ENABLED=0`) using `modernc.org/sqlite` keeps both client and server single-binary and cross-compilable with minimal dependencies.
- Git repositories store only opaque session pointers (`Agsync-Session: ags_...@rev_...` or `.agsync/refs/<id>.json`), keeping transcripts private by default unlike Git LFS.
