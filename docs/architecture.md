# Architecture & Security Model

`agsync` separates **where session references live** (your Git repository) from **where session contents live** (your self-hosted `agsync-server`).

```text
Developer Machine A                          Self-Hosted Server
┌──────────────────────────────┐             ┌─────────────────────────────┐
│ Claude / Codex / Antigravity │             │ agsync-server (Go binary)   │
│            │                 │             │  - SQLite (users, API keys, │
│            ▼                 │   HTTPS +   │    sessions, revisions, ACL)│
│ pre-commit / prepare-commit  │── Bearer ──▶│  - Content-addressed blobs  │
│ post-commit -> pre-push      │   API Key   │    ($DATA_DIR/blobs/ab/...) │
│   - Secret redaction         │             └──────────────┬──────────────┘
│   - Optional AES-256-GCM     │                            │
└──────────────┬───────────────┘                            │ agsync pull
               │ git push (opaque refs only)                ▼
               ▼                             Developer Machine B
        ┌─────────────┐                      ┌─────────────────────────────┐
        │  Git Remote │───── git pull ──────▶│ Resolve accessible refs     │
        └─────────────┘                      │ Decrypt & remap repo paths  │
                                             │ Hydrate into local agent    │
                                             └─────────────────────────────┘
```

## Components

### 1. Client (`cmd/agsync`, `internal/client`)
- **Adapter Registry (`internal/adapter`)**: Discovers sessions belonging to the current repo across Claude Code, Codex, and Antigravity CLI, exports both lossless native files and a normalized transcript, and restores pulled bundles back into local agent directories with workspace paths remapped.
- **Bundle Engine (`internal/bundle`)**: Produces deterministic `tar.gz` archives containing:
  - `manifest.json` — portable metadata (`agent`, `native_session_id`, `title`, timestamps, redaction count).
  - `canonical.jsonl` — agent-agnostic transcript events rendered by `agsync view`.
  - `raw/...` — lossless native agent files with workspace roots replaced by `{{AGSYNC_REPO_ROOT}}`.
- **Local Spool (`.git/agsync/`)**: Never committed to Git. Stores:
  - `state.json` — maps `(agent, native_session_id)` to its stable remote `ref` (`ags_...`), last synced content hash, and parent revision ID.
  - `outbox/` — queued bundles waiting to be uploaded on `pre-push` or `agsync push`.
  - `cache/` — content-addressed local cache of packed bundles.

### 2. Server (`cmd/agsync-server`, `internal/server`)
- Single static Go binary using pure-Go SQLite (`modernc.org/sqlite`) in WAL mode.
- Stores metadata, hashed API keys, revision history, and per-session access grants in `$DATA_DIR/agsync.db`.
- Stores uploaded bundle blobs content-addressed by SHA-256 in `$DATA_DIR/blobs/<aa>/<sha256>`, deduplicating identical uploads automatically.

## Sync Protocol

1. **Snapshot (local, offline):** On commit (or `agsync push --all`), changed relevant sessions are exported, scrubbed for secrets, compressed, optionally encrypted, and queued in `.git/agsync/outbox/`.
2. **Deduplication:** Before creating a new revision, the client compares the bundle's SHA-256 with the last recorded digest for that session. Identical snapshots are skipped.
3. **Upload (`pre-push` or `agsync push`):**
   - `POST /v1/sessions/{ref}/revisions/{rev}` registers metadata and returns `upload_required: false` if the server already has that blob digest.
   - `PUT /v1/sessions/{ref}/revisions/{rev}/blob` streams the binary payload; the server verifies byte length and SHA-256 before marking the revision available.
4. **Pull (`agsync pull`):**
   - Scans commit trailers (`Agsync-Session: <ref>@<rev>`) and `.agsync/refs/*.json`.
   - Calls `POST /v1/sessions/resolve` with discovered refs.
   - Downloads blobs for accessible revisions, verifies SHA-256, unpacks/decrypts, and invokes the matching adapter's `Restore` with `TargetRepoRoot` remapped to the current checkout.
   - Updates `.git/agsync/state.json` so continuing a restored session on Machine B pushes new revisions under the **same** remote `ref` with `parent_rev_id` chained to Machine A's revision.

## Privacy & Security Model

1. **Opaque Git Pointers**: Repositories only ever receive opaque IDs (`ags_<16-hex>@rev_<16-hex>`). No prompts, titles, agent names, file paths, or user identities are written to Git.
2. **Private-by-Default ACLs**:
   - Every new session defaults to `visibility = "private"` and is readable only by its owner.
   - Unauthorized callers calling `POST /v1/sessions/resolve` receive an empty list for inaccessible refs; direct blob downloads return `404 Not Found` (preventing existence leaks).
   - Owners can explicitly share or revoke access per user via `agsync share <ref> --user <username>` and `agsync unshare`.
3. **Local Secret Redaction (On by Default)**:
   - Text files (`.jsonl`, `.json`, `.md`, `.pbtxt`, etc.) are scanned locally before bundling for Anthropic, OpenAI, AWS, GitHub, Google, Slack, Stripe, agsync API keys, PEM private keys, and Bearer tokens, replacing matches with `[REDACTED:<TYPE>]`.
   - Binary files (such as Antigravity SQLite `.db` snapshots) are preserved untouched so database integrity is maintained.
4. **Optional Client-Side E2EE**:
   - Configure `--encryption-key` during `agsync login` or via `AGSYNC_ENCRYPTION_KEY`.
   - Bundles are wrapped in an authenticated `AGSE1` envelope (`AES-256-GCM` with per-bundle random 16-byte HKDF-SHA256 salt and 12-byte nonce) before leaving the client.
   - The server stores only ciphertext and cannot inspect session contents.
5. **Hashed API Keys**: Raw API keys (`ags_live_...`) are displayed once on creation; the server stores only SHA-256 digests and supports instant revocation.
