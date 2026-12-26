# Supported Agents & Restore Behavior

`agsync` currently targets three CLI coding agents via pluggable adapters in `internal/adapter`.

| Agent | Adapter Name | Default Storage Dir | Override Env / Config |
| :--- | :--- | :--- | :--- |
| **Claude Code CLI** | `claude` | `~/.claude` | `CLAUDE_CONFIG_DIR` / `claude_dir` |
| **Codex CLI** | `codex` | `~/.codex` | `CODEX_HOME` / `codex_dir` |
| **Antigravity CLI** | `antigravity` | `~/.gemini/antigravity-cli` | `ANTIGRAVITY_CLI_DIR` / `antigravity_dir` |

---

## Claude Code CLI (`claude`)

- **Discovery**: Matches project directories under `~/.claude/projects/<encoded-cwd>/` (replacing characters outside `[A-Za-z0-9-]` with `-`, handling symlink aliases) and verifies `cwd` inside each `<session-uuid>.jsonl`. Extracts titles from `ai-title` events (fallback: first user prompt) and touched files from `tool_use` blocks.
- **Export**: Bundles `raw/session.jsonl` plus optional sidecar directories (`<session-uuid>/subagents/`, `tool-results/`, up to 25 MiB) and extracts `canonical.jsonl`. Rewrites workspace root paths to `{{AGSYNC_REPO_ROOT}}`.
- **Restore**:
  - Writes `<session-uuid>.jsonl` and sidecar files into `~/.claude/projects/<encoded-target-cwd>/` with paths rewritten to the target checkout.
  - Appends a resume entry to `~/.claude/history.jsonl` if not already present.
  - **Conflict safety**:
    - Identical content → skipped.
    - Remote extends local (fast-forward) → backs up local to `.agsync-bak` and updates.
    - Local is already ahead of remote → skipped.
    - Local and remote diverged → restores the remote copy under a forked session ID (`<id>-sync-<hash>`) so neither conversation is lost.

---

## Codex CLI (`codex`)

- **Discovery**: Scans `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl`, inspecting `session_meta` (`cwd` and `runtime_workspace_roots`) for fast repo matching. Reads titles from `~/.codex/session_index.jsonl` (fallback: first user message) and extracts touched files from `apply_patch` / tool payloads.
- **Export**: Bundles `raw/rollout.jsonl` (preserving relative date path and CLI/provider metadata in `manifest.json`) and extracts `canonical.jsonl`.
- **Restore**:
  - Writes the rollout file under `~/.codex/sessions/<original-rel-path>` with paths remapped to the target checkout (applying the same fast-forward / fork safety as Claude Code).
  - Upserts the session into `~/.codex/session_index.jsonl`.
  - If `~/.codex/state_5.sqlite` exists, upserts the thread into the `threads` table with the target `rollout_path` and `cwd` (non-fatal if locked by a running Codex instance).

---

## Antigravity CLI (`antigravity`)

- **Discovery**: Queries `~/.gemini/antigravity-cli/conversation_summaries.db` (read-only, top-level conversations where `workspace_uris` matches the repository), with a fallback scan of `history.jsonl` for brand-new conversations. Extracts touched files from `brain/<id>/.system_generated/logs/transcript.jsonl` and fingerprints both `conversations/<id>.db` and its `-wal` file so changes in live sessions are detected immediately.
- **Export**:
  - Uses SQLite read-only `VACUUM INTO` to capture an atomic, self-contained single-file snapshot of `conversations/<id>.db` — safe even while Antigravity CLI is actively running in WAL mode.
  - Includes `annotations/<id>.pbtxt` and `brain/<id>/` artifacts and transcript logs (`transcript.jsonl`, `transcript_full.jsonl`), skipping volatile `.lock` files and bulky `.system_generated/steps/` dumps.
  - Builds `canonical.jsonl` directly from `transcript.jsonl`.
- **Restore**:
  - Checks `presence/<id>.lock` before overwriting: if the conversation is currently open in Antigravity CLI, restore safely skips it unless `--force` is passed.
  - Atomically writes `conversations/<id>.db` (backing up any differing local copy to `.agsync-bak`), restores `annotations/<id>.pbtxt` and `brain/<id>/` with paths rewritten to the target checkout.
  - Upserts a summary record into `conversation_summaries.db` (if present) with `workspace_uris = ["file://<target-repo-root>"]` and ensures an entry in `history.jsonl`.

---

## Adding a New Agent Adapter

Implement the `adapter.Adapter` interface in `internal/adapter/`:

```go
type Adapter interface {
    Name() string
    Discover(repoRoot string) ([]Session, error)
    Export(sess Session) (*ExportResult, error)
    Restore(b *bundle.UnpackedBundle, opts RestoreOptions) (*RestoreResult, error)
}
```

Register your adapter in `DefaultRegistry` in `internal/adapter/adapter.go` and add a round-trip test in `internal/adapter/adapter_test.go`.
