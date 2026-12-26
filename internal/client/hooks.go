package client

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/agsync/agsync/internal/gitutil"
)

const (
	hookStartMarker = "# >>> agsync hook start >>>"
	hookEndMarker   = "# <<< agsync hook end <<<"
)

var managedHooks = []struct {
	name string
	cmd  string
}{
	{name: "pre-commit", cmd: `agsync hook pre-commit`},
	{name: "prepare-commit-msg", cmd: `agsync hook prepare-commit-msg "$1" "$2" "$3"`},
	{name: "post-commit", cmd: `agsync hook post-commit`},
	{name: "pre-push", cmd: `agsync hook pre-push "$1" "$2"`},
}

func hookSnippet(cmd string) string {
	return strings.Join([]string{
		hookStartMarker,
		`if [ "${AGSYNC_DISABLED:-0}" != "1" ] && command -v agsync >/dev/null 2>&1; then`,
		"  " + cmd,
		`fi`,
		hookEndMarker,
	}, "\n")
}

// InstallHooks installs or updates agsync git hooks non-destructively (preserving any existing hooks).
func InstallHooks(repoRoot string) (string, error) {
	hooksDir, err := gitutil.HooksDir(repoRoot)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return "", err
	}

	for _, h := range managedHooks {
		p := filepath.Join(hooksDir, h.name)
		snippet := hookSnippet(h.cmd)

		existingBytes, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			content := "#!/bin/sh\nset -e\n\n" + snippet + "\n"
			if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
				return "", fmt.Errorf("write hook %s: %w", h.name, err)
			}
			continue
		}
		if err != nil {
			return "", err
		}

		updated := upsertHookBlock(string(existingBytes), snippet)
		if err := os.WriteFile(p, []byte(updated), 0o755); err != nil {
			return "", fmt.Errorf("update hook %s: %w", h.name, err)
		}
	}
	return hooksDir, nil
}

// UninstallHooks removes agsync blocks from git hooks, deleting files that only contained agsync.
func UninstallHooks(repoRoot string) error {
	hooksDir, err := gitutil.HooksDir(repoRoot)
	if err != nil {
		return err
	}
	for _, h := range managedHooks {
		p := filepath.Join(hooksDir, h.name)
		raw, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		cleaned := removeHookBlock(string(raw))
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" || trimmed == "#!/bin/sh" || trimmed == "#!/bin/sh\nset -e" {
			_ = os.Remove(p)
		} else {
			if err := os.WriteFile(p, []byte(cleaned), 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

// HookStatus reports which managed hooks are currently installed.
func HookStatus(repoRoot string) (string, map[string]bool, error) {
	hooksDir, err := gitutil.HooksDir(repoRoot)
	if err != nil {
		return "", nil, err
	}
	status := make(map[string]bool, len(managedHooks))
	for _, h := range managedHooks {
		raw, err := os.ReadFile(filepath.Join(hooksDir, h.name))
		status[h.name] = err == nil && strings.Contains(string(raw), hookStartMarker)
	}
	return hooksDir, status, nil
}

func upsertHookBlock(content, snippet string) string {
	start := strings.Index(content, hookStartMarker)
	end := strings.Index(content, hookEndMarker)
	if start >= 0 && end > start {
		return content[:start] + snippet + content[end+len(hookEndMarker):]
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + "\n" + snippet + "\n"
}

func removeHookBlock(content string) string {
	start := strings.Index(content, hookStartMarker)
	end := strings.Index(content, hookEndMarker)
	if start < 0 || end <= start {
		return content
	}
	after := content[end+len(hookEndMarker):]
	after = strings.TrimPrefix(after, "\n")
	before := strings.TrimRight(content[:start], "\n")
	if before == "" {
		return after
	}
	if after == "" {
		return before + "\n"
	}
	return before + "\n\n" + after
}

// RunPreCommit discovers changed relevant sessions, packs them into the local outbox,
// and prepares pointer references (either staging .agsync/refs/<id>.json or saving pending trailers).
func (e *Engine) RunPreCommit() error {
	all, errs := e.Discover(nil)
	for _, err := range errs {
		fmt.Fprintf(e.Err, "agsync: warning: %v\n", err)
	}
	if len(all) == 0 {
		return nil
	}
	state, err := e.Spool.LoadState()
	if err != nil {
		return err
	}
	stagedFiles, _ := gitutil.StagedFiles(e.RepoRoot)
	lastCommit := gitutil.LastCommitTime(e.RepoRoot)

	relevant := e.SelectRelevantSessions(all, state, stagedFiles, lastCommit)
	if len(relevant) == 0 {
		state.PendingRefs = nil
		return e.Spool.SaveState(state)
	}

	queued, err := e.SnapshotSessions(relevant, SnapshotOptions{
		Visibility:   "private",
		WritePointer: e.Config.PointerMode == PointerModeFile,
	})
	if err != nil {
		return err
	}

	// Reload state after SnapshotSessions updated it, then save PendingRefs for prepare-commit-msg/post-commit.
	state, err = e.Spool.LoadState()
	if err != nil {
		return err
	}
	state.PendingRefs = queued
	if err := e.Spool.SaveState(state); err != nil {
		return err
	}

	if len(queued) > 0 {
		fmt.Fprintf(e.Err, "agsync: staged %d coding agent session(s) for sync\n", len(queued))
	}
	return nil
}

// RunPrepareCommitMsg appends Agsync-Session trailers when pointer_mode == "trailer".
func (e *Engine) RunPrepareCommitMsg(commitMsgFile, commitSource string) error {
	if e.Config.PointerMode != PointerModeTrailer {
		return nil
	}
	// Avoid mutating merge or squash messages unless explicitly staged in pre-commit.
	if commitSource == "merge" {
		return nil
	}
	state, err := e.Spool.LoadState()
	if err != nil || len(state.PendingRefs) == 0 {
		return err
	}
	return InjectCommitTrailers(commitMsgFile, state.PendingRefs)
}

// RunPostCommit links the newly created commit SHA to queued outbox items and
// optionally uploads immediately if sync_on_commit is enabled.
func (e *Engine) RunPostCommit() error {
	state, err := e.Spool.LoadState()
	if err != nil || len(state.PendingRefs) == 0 {
		return err
	}
	head, _ := gitutil.HeadCommit(e.RepoRoot)
	for _, pr := range state.PendingRefs {
		if head != "" {
			_ = e.Spool.UpdateOutboxCommitSHA(pr.RevisionID, head)
		}
	}
	state.PendingRefs = nil
	if err := e.Spool.SaveState(state); err != nil {
		return err
	}

	if e.Config.SyncOnCommit {
		res, err := e.FlushOutbox(nil)
		if err != nil {
			// Never break a local commit if offline or server unreachable; pre-push will retry.
			fmt.Fprintf(e.Err, "agsync: warning: sync-on-commit deferred (will retry on push): %v\n", err)
			return nil
		}
		if res.Uploaded+res.Deduplicated > 0 {
			fmt.Fprintf(e.Err, "agsync: synced %d session revision(s) to server\n", res.Uploaded+res.Deduplicated)
		}
	}
	return nil
}

// RunPrePush flushes queued session snapshots to the server before git push completes.
func (e *Engine) RunPrePush(stdin io.Reader) error {
	items, err := e.Spool.ListOutbox()
	if err != nil || len(items) == 0 {
		return err
	}

	// Collect refs referenced by commits being pushed, if stdin ranges are provided.
	var filter map[string]bool
	ranges, _ := gitutil.ParsePrePushRanges(stdin)
	if len(ranges) > 0 {
		filter = make(map[string]bool)
		for _, r := range ranges {
			if trailers, err := gitutil.ScanTrailers(e.RepoRoot, r, TrailerKey); err == nil {
				for _, tr := range trailers {
					filter[tr.Ref] = true
				}
			}
		}
		// In file mode, trailers might be empty; flush all queued outbox items instead.
		if len(filter) == 0 {
			filter = nil
		}
	}

	res, err := e.FlushOutbox(filter)
	if err != nil {
		return fmt.Errorf("agsync pre-push sync failed (run `AGSYNC_DISABLED=1 git push` to bypass): %w", err)
	}
	if res.Uploaded+res.Deduplicated > 0 {
		fmt.Fprintf(e.Err, "agsync: synced %d session revision(s) (%d uploaded, %d deduplicated)\n",
			res.Uploaded+res.Deduplicated, res.Uploaded, res.Deduplicated)
	}
	return nil
}
