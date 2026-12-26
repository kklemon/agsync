# Contributing to agsync

Thank you for your interest in contributing to `agsync`!

## Development Setup

Requirements:
- Go 1.24+ (tested on Go 1.26)
- Git
- Docker (optional, for testing server container builds)

```bash
git clone https://github.com/agsync/agsync.git
cd agsync
make test
make build
```

## Project Layout

- `cmd/agsync` — Client CLI entrypoint
- `cmd/agsync-server` — Self-hosted server & user/key admin CLI
- `internal/adapter` — Pluggable coding agent adapters (`claude`, `codex`, `antigravity`)
- `internal/api` — Shared JSON wire types
- `internal/bundle` — Deterministic `tar.gz` packing, secret redaction, AES-256-GCM encryption
- `internal/client` — Config, HTTP client, local spool/outbox, pointer parsing, Git hooks
- `internal/gitutil` — Git repository and trailer utilities
- `internal/server` — SQLite store, API key auth, ACL enforcement, blob storage, HTTP handlers

## Adding a New Coding Agent Adapter

1. Create `internal/adapter/<agent>.go` implementing `adapter.Adapter`.
2. Ensure `Discover` handles symlinks via `gitutil.CanonicalPath` and matches repo subdirectories safely.
3. Ensure `Export` rewrites workspace root paths to `bundle.RepoRootToken` and extracts `CanonicalEvent` items for `agsync view`.
4. Ensure `Restore` remaps paths to `opts.TargetRepoRoot` and never silently destroys diverged local sessions.
5. Add round-trip unit tests with synthetic fixtures (never commit real user transcripts or secrets).
6. Document storage paths and restore semantics in `docs/agents.md`.

## Pull Request Checklist

- [ ] `make fmt && make vet && make test` passes without warnings or races.
- [ ] No real personal sessions, paths, or credentials in fixtures or tests.
- [ ] Relevant documentation in `docs/` updated.
