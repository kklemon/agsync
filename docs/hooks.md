# Git Hooks & Pointer Modes

Running `agsync init` writes `.agsync/config.json` and installs four lightweight, non-destructive Git hooks.

## Hook Lifecycle

1. **`pre-commit` (fast, local, offline)**
   - Discovers local sessions for this repository across enabled agents.
   - Selects sessions that have changed since their last sync and are relevant to the commit (file overlap with staged files, updated since last commit, or within `lookback_hours`).
   - Packs bundles into `.git/agsync/outbox/` with secret redaction and optional E2EE.
   - In `file` mode, writes and stages `.agsync/refs/<ref>.json`.
   - In `trailer` mode, records pending refs in `.git/agsync/state.json`.
2. **`prepare-commit-msg`**
   - In `trailer` mode, appends `Agsync-Session: <ref>@<rev>` trailers cleanly to the commit message (separated properly from Conventional Commit subjects and placed before `#` comment lines).
3. **`post-commit`**
   - Attaches the newly created commit SHA to queued outbox items and clears pending refs.
   - If `sync_on_commit: true`, uploads immediately (non-fatal if offline; `pre-push` retries automatically).
4. **`pre-push`**
   - Flushes queued session snapshots to `agsync-server` before `git push` completes so every pushed pointer resolves on the remote server.

## Pointer Modes

Configure in `.agsync/config.json` or via `agsync init --mode <trailer|file>`:

### `trailer` (Default)
Appends an opaque Git trailer to commits:

```text
feat: add streaming parser

Agsync-Session: ags_8a31ddfdd9e9e88f@rev_07ae5960db74bf10
```

- Zero extra files in the working tree and zero merge conflicts.
- Survives `git rebase`, `git cherry-pick`, and PR merges that preserve commit trailers.

### `file`
Writes one immutable opaque JSON file per session under `.agsync/refs/<ref>.json`:

```json
{
  "version": 1,
  "ref": "ags_8a31ddfdd9e9e88f",
  "revision": "rev_07ae5960db74bf10",
  "updated_at": "2026-12-26T18:30:00Z"
}
```

- Survives GitHub "Squash and Merge" even when commit trailers are dropped.
- One file per session avoids merge conflicts between branches.

> `agsync pull` reads **both** commit trailers and `.agsync/refs/*.json` regardless of the configured mode.

## Repository Configuration (`.agsync/config.json`)

```json
{
  "pointer_mode": "trailer",
  "sync_on_commit": false,
  "lookback_hours": 24,
  "agents": ["claude", "codex", "antigravity"]
}
```

- `lookback_hours`: Age window for sessions without direct staged-file overlap. Set to `-1` to disable the age cutoff.
- `sync_on_commit`: Set `true` to upload right after commit rather than waiting for `git push`.

## Hook Management & Bypassing

```bash
agsync hooks status      # Inspect installed hooks
agsync hooks install     # Install/update hooks (preserves existing user hooks)
agsync hooks uninstall   # Cleanly remove only agsync-managed blocks

# Bypass hooks for a single command:
AGSYNC_DISABLED=1 git commit -m "wip"
AGSYNC_DISABLED=1 git push
```

`agsync` wraps its hook calls between `# >>> agsync hook start >>>` and `# <<< agsync hook end <<<` markers so pre-existing hooks (such as Husky, lefthook, or custom scripts) remain intact.
