package client

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/adapter"
	"github.com/agsync/agsync/internal/api"
	"github.com/agsync/agsync/internal/bundle"
	"github.com/agsync/agsync/internal/gitutil"
)

// Engine coordinates local session discovery, packing, outbox queuing, pushing, and pulling.
type Engine struct {
	RepoRoot string
	Config   *EffectiveConfig
	Registry *adapter.Registry
	Spool    *Spool
	Out      io.Writer
	Err      io.Writer
}

// NewEngine constructs an Engine for repoRoot using merged global+repo configuration.
func NewEngine(repoRoot string, out, errOut io.Writer) (*Engine, error) {
	canonRoot, err := gitutil.RepoRoot(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("not inside a git repository: %w", err)
	}
	cfg, err := LoadEffectiveConfig(canonRoot)
	if err != nil {
		return nil, err
	}
	spool, err := OpenSpool(canonRoot)
	if err != nil {
		return nil, err
	}
	return &Engine{
		RepoRoot: canonRoot,
		Config:   cfg,
		Registry: adapter.DefaultRegistry(cfg.Dirs),
		Spool:    spool,
		Out:      out,
		Err:      errOut,
	}, nil
}

// Discover lists local coding agent sessions matching this repository.
func (e *Engine) Discover(onlyAgents []string) ([]adapter.Session, []error) {
	agents := onlyAgents
	if len(agents) == 0 {
		agents = e.Config.Agents
	}
	return e.Registry.DiscoverAll(e.RepoRoot, agents)
}

// SelectRelevantSessions chooses local sessions relevant to the current commit.
func (e *Engine) SelectRelevantSessions(all []adapter.Session, state *LocalState, stagedFiles []string, lastCommit time.Time) []adapter.Session {
	stagedSet := make(map[string]struct{}, len(stagedFiles))
	for _, f := range stagedFiles {
		stagedSet[f] = struct{}{}
	}

	var cutoff time.Time
	if e.Config.LookbackHours > 0 {
		cutoff = time.Now().UTC().Add(-time.Duration(e.Config.LookbackHours) * time.Hour)
	}

	var selected []adapter.Session
	for _, s := range all {
		prev, hasPrev := state.Sessions[sessionStateKey(s.Agent, s.NativeID)]
		if hasPrev && prev.LastFingerprint == s.Fingerprint && s.Fingerprint != "" {
			// Unchanged since last sync/snapshot.
			continue
		}

		// Strongest signal: agent touched a file being committed right now.
		fileOverlap := false
		for _, tf := range s.TouchedFiles {
			if _, ok := stagedSet[tf]; ok {
				fileOverlap = true
				break
			}
		}
		if fileOverlap {
			selected = append(selected, s)
			continue
		}

		// Time-based relevance: updated since the last commit OR within lookback window.
		if !lastCommit.IsZero() && s.UpdatedAt.After(lastCommit) {
			selected = append(selected, s)
			continue
		}
		if cutoff.IsZero() || s.UpdatedAt.After(cutoff) {
			selected = append(selected, s)
		}
	}
	return selected
}

// SnapshotOptions controls how sessions are exported and queued.
type SnapshotOptions struct {
	Visibility   string
	CommitSHA    string
	WritePointer bool // true in file mode or when explicitly attaching pointers
}

// SnapshotSessions exports, packs, and enqueues the given sessions into the local outbox.
// Sessions whose packed content hash has not changed since the previous revision are skipped.
func (e *Engine) SnapshotSessions(sessions []adapter.Session, opts SnapshotOptions) ([]PendingRef, error) {
	state, err := e.Spool.LoadState()
	if err != nil {
		return nil, err
	}
	repoFP := gitutil.RepoFingerprint(e.RepoRoot)
	packOpts := bundle.PackOptions{
		RedactSecrets: e.Config.RedactSecrets,
		EncryptionKey: e.Config.EncryptionKey,
	}

	var queued []PendingRef
	for _, sess := range sessions {
		adp, ok := e.Registry.Get(sess.Agent)
		if !ok {
			continue
		}
		exp, err := adp.Export(sess)
		if err != nil {
			fmt.Fprintf(e.Err, "agsync: warning: export %s/%s failed: %v\n", sess.Agent, sess.NativeID, err)
			continue
		}
		blob, digest, err := bundle.Pack(exp.Manifest, exp.Canonical, exp.Files, packOpts)
		if err != nil {
			fmt.Fprintf(e.Err, "agsync: warning: pack %s/%s failed: %v\n", sess.Agent, sess.NativeID, err)
			continue
		}

		key := sessionStateKey(sess.Agent, sess.NativeID)
		prev, exists := state.Sessions[key]

		// Content-level deduplication: skip if packed content hasn't changed.
		if exists && prev.LastContentSHA256 == digest && prev.LastRevID != "" {
			prev.LastFingerprint = sess.Fingerprint
			state.Sessions[key] = prev
			continue
		}

		ref := prev.Ref
		if ref == "" {
			ref, err = newOpaqueID("ags")
			if err != nil {
				return nil, err
			}
		}
		revID, err := newOpaqueID("rev")
		if err != nil {
			return nil, err
		}

		vis := opts.Visibility
		if vis == "" {
			vis = "private"
		}

		item := OutboxItem{
			Ref:        ref,
			RevisionID: revID,
			CreatedAt:  time.Now().UTC(),
			Request: api.PushRevisionRequest{
				RepoFingerprint: repoFP,
				Agent:           sess.Agent,
				NativeSessionID: sess.NativeID,
				Title:           exp.Manifest.Title,
				ParentRevID:     prev.LastRevID,
				CommitSHA:       opts.CommitSHA,
				ContentSHA256:   digest,
				SizeBytes:       int64(len(blob)),
				Encrypted:       e.Config.EncryptionKey != "",
				Visibility:      vis,
			},
		}
		if err := e.Spool.Enqueue(item, blob); err != nil {
			return nil, fmt.Errorf("enqueue %s/%s: %w", sess.Agent, sess.NativeID, err)
		}

		if opts.WritePointer && e.Config.PointerMode == PointerModeFile {
			relPath, err := WriteFilePointer(e.RepoRoot, ref, revID)
			if err != nil {
				return nil, fmt.Errorf("write pointer file: %w", err)
			}
			if err := gitutil.AddPath(e.RepoRoot, relPath); err != nil {
				return nil, fmt.Errorf("stage pointer file %s: %w", relPath, err)
			}
		}

		state.Sessions[key] = SessionState{
			Ref:               ref,
			Agent:             sess.Agent,
			NativeID:          sess.NativeID,
			LastFingerprint:   sess.Fingerprint,
			LastContentSHA256: digest,
			LastRevID:         revID,
			LastSyncedRevID:   prev.LastSyncedRevID,
			UpdatedAt:         time.Now().UTC(),
		}

		queued = append(queued, PendingRef{
			Ref:        ref,
			RevisionID: revID,
			Agent:      sess.Agent,
			NativeID:   sess.NativeID,
		})
	}

	if err := e.Spool.SaveState(state); err != nil {
		return nil, err
	}
	return queued, nil
}

// FlushResult summarizes an outbox upload run.
type FlushResult struct {
	Uploaded     int
	Deduplicated int
	Failed       int
}

// FlushOutbox pushes pending outbox snapshots to the central server.
// If onlyRefs is non-empty, only items matching one of those refs are pushed.
func (e *Engine) FlushOutbox(onlyRefs map[string]bool) (*FlushResult, error) {
	items, err := e.Spool.ListOutbox()
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return &FlushResult{}, nil
	}

	httpClient, err := NewHTTPClient(e.Config.ServerURL, e.Config.APIKey)
	if err != nil {
		return nil, err
	}
	state, err := e.Spool.LoadState()
	if err != nil {
		return nil, err
	}

	res := &FlushResult{}
	var firstErr error
	for _, item := range items {
		if len(onlyRefs) > 0 && !onlyRefs[item.Ref] {
			continue
		}
		blob, err := e.Spool.ReadOutboxBlob(item.RevisionID)
		if err != nil {
			res.Failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		uploaded, err := httpClient.PushRevision(item.Ref, item.RevisionID, item.Request, blob)
		if err != nil {
			res.Failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("push %s@%s: %w", item.Ref, item.RevisionID, err)
			}
			continue
		}
		if uploaded {
			res.Uploaded++
		} else {
			res.Deduplicated++
		}
		e.Spool.RemoveOutbox(item.RevisionID)

		key := sessionStateKey(item.Request.Agent, item.Request.NativeSessionID)
		if st, ok := state.Sessions[key]; ok {
			st.LastSyncedRevID = item.RevisionID
			state.Sessions[key] = st
		}
	}
	_ = e.Spool.SaveState(state)
	return res, firstErr
}

// PullOptions configures `agsync pull`.
type PullOptions struct {
	ExplicitRef string
	RevRange    string
	Restore     bool
	Force       bool
	AllRevs     bool
}

// PullSummary reports the outcome of a pull run.
type PullSummary struct {
	PointersFound int
	Accessible    int
	Restored      []adapter.RestoreResult
	CachedOnly    []api.ResolvedSession
}

// Pull resolves repository pointers against the server, downloads accessible sessions,
// and optionally restores them into their native local agent directories.
func (e *Engine) Pull(opts PullOptions) (*PullSummary, error) {
	httpClient, err := NewHTTPClient(e.Config.ServerURL, e.Config.APIKey)
	if err != nil {
		return nil, err
	}

	var pointers []Pointer
	if opts.ExplicitRef != "" {
		ref, rev := gitutil.ParseTrailerValue(opts.ExplicitRef)
		pointers = []Pointer{{Ref: ref, Revision: rev, Source: "explicit"}}
	} else {
		pointers, err = DiscoverRepoPointers(e.RepoRoot, opts.RevRange)
		if err != nil {
			return nil, err
		}
		if !opts.AllRevs {
			pointers = DeduplicateLatestByRef(pointers)
		}
	}

	summary := &PullSummary{PointersFound: len(pointers)}
	if len(pointers) == 0 {
		return summary, nil
	}

	queries := make([]api.ResolveRefQuery, 0, len(pointers))
	for _, p := range pointers {
		queries = append(queries, api.ResolveRefQuery{
			Ref:      p.Ref,
			Revision: p.Revision,
		})
	}

	resolved, err := httpClient.Resolve(queries)
	if err != nil {
		return nil, err
	}
	summary.Accessible = len(resolved)

	state, err := e.Spool.LoadState()
	if err != nil {
		return nil, err
	}

	for _, rs := range resolved {
		blob, cached := e.Spool.GetCache(rs.ContentSHA256)
		if !cached {
			blob, err = httpClient.DownloadBlob(rs.Ref, rs.RevisionID, rs.ContentSHA256)
			if err != nil {
				return summary, fmt.Errorf("download %s@%s: %w", rs.Ref, rs.RevisionID, err)
			}
			_ = e.Spool.PutCache(rs.ContentSHA256, blob)
		}

		if !opts.Restore {
			summary.CachedOnly = append(summary.CachedOnly, rs)
			continue
		}

		unpacked, err := bundle.Unpack(blob, e.Config.EncryptionKey)
		if err != nil {
			return summary, fmt.Errorf("unpack %s@%s: %w", rs.Ref, rs.RevisionID, err)
		}

		adp, ok := e.Registry.Get(unpacked.Manifest.Agent)
		if !ok {
			fmt.Fprintf(e.Err, "agsync: warning: no adapter installed for agent %q (ref %s cached locally)\n", unpacked.Manifest.Agent, rs.Ref)
			summary.CachedOnly = append(summary.CachedOnly, rs)
			continue
		}

		res, err := adp.Restore(unpacked, adapter.RestoreOptions{
			TargetRepoRoot: e.RepoRoot,
			Force:          opts.Force,
		})
		if err != nil {
			return summary, fmt.Errorf("restore %s (%s): %w", rs.Ref, unpacked.Manifest.Agent, err)
		}
		summary.Restored = append(summary.Restored, *res)

		// Record mapping in local state so continuing this session on this machine
		// pushes new revisions to the SAME remote ref!
		if !res.Forked {
			key := sessionStateKey(res.Agent, res.NativeID)
			state.Sessions[key] = SessionState{
				Ref:               rs.Ref,
				Agent:             res.Agent,
				NativeID:          res.NativeID,
				LastContentSHA256: rs.ContentSHA256,
				LastRevID:         rs.RevisionID,
				LastSyncedRevID:   rs.RevisionID,
				UpdatedAt:         time.Now().UTC(),
			}
		}
	}

	_ = e.Spool.SaveState(state)
	return summary, nil
}

// LoadBundleForView fetches a session bundle (from cache or server) and unpacks it.
func (e *Engine) LoadBundleForView(ref, revID string) (*api.ResolvedSession, *bundle.UnpackedBundle, error) {
	ref, parsedRev := gitutil.ParseTrailerValue(ref)
	if revID == "" {
		revID = parsedRev
	}

	httpClient, err := NewHTTPClient(e.Config.ServerURL, e.Config.APIKey)
	if err != nil {
		return nil, nil, err
	}

	resolved, err := httpClient.Resolve([]api.ResolveRefQuery{{Ref: ref, Revision: revID}})
	if err != nil {
		return nil, nil, err
	}
	if len(resolved) == 0 {
		return nil, nil, fmt.Errorf("session %q not found or you do not have access", ref)
	}
	rs := resolved[0]

	blob, cached := e.Spool.GetCache(rs.ContentSHA256)
	if !cached {
		blob, err = httpClient.DownloadBlob(rs.Ref, rs.RevisionID, rs.ContentSHA256)
		if err != nil {
			return nil, nil, err
		}
		_ = e.Spool.PutCache(rs.ContentSHA256, blob)
	}

	unpacked, err := bundle.Unpack(blob, e.Config.EncryptionKey)
	if err != nil {
		return nil, nil, err
	}
	return &rs, unpacked, nil
}

// FormatCanonical renders an unpacked session transcript for terminal viewing.
func FormatCanonical(w io.Writer, rs *api.ResolvedSession, b *bundle.UnpackedBundle, limit int) {
	fmt.Fprintf(w, "Session:   %s @ %s\n", rs.Ref, rs.RevisionID)
	fmt.Fprintf(w, "Agent:     %s (%s)\n", b.Manifest.Agent, b.Manifest.NativeSessionID)
	if b.Manifest.Title != "" {
		fmt.Fprintf(w, "Title:     %s\n", b.Manifest.Title)
	}
	fmt.Fprintf(w, "Owner:     %s (%s)\n", rs.OwnerUsername, rs.Visibility)
	if rs.CommitSHA != "" {
		fmt.Fprintf(w, "Commit:    %s\n", rs.CommitSHA)
	}
	fmt.Fprintf(w, "Updated:   %s\n", rs.UpdatedAt.Format(time.RFC3339))
	if b.Manifest.RedactionCount > 0 {
		fmt.Fprintf(w, "Redacted:  %d potential secret(s)\n", b.Manifest.RedactionCount)
	}
	fmt.Fprintln(w, strings.Repeat("-", 72))

	events := b.Canonical
	if len(events) == 0 {
		fmt.Fprintln(w, "(No canonical transcript events recorded in this bundle.)")
		return
	}
	if limit > 0 && len(events) > limit {
		fmt.Fprintf(w, "... showing last %d of %d events (use --limit 0 for all) ...\n\n", limit, len(events))
		events = events[len(events)-limit:]
	}
	for _, ev := range events {
		ts := ""
		if !ev.Timestamp.IsZero() {
			ts = ev.Timestamp.Format("15:04:05") + " "
		}
		header := strings.ToUpper(ev.Role)
		if ev.Kind == "tool_call" && ev.Name != "" {
			header = fmt.Sprintf("TOOL_CALL[%s]", ev.Name)
		} else if ev.Kind == "tool_result" {
			header = "TOOL_OUTPUT"
		}
		fmt.Fprintf(w, "[%s%s]\n", ts, header)
		body := strings.TrimSpace(ev.Content)
		if len(body) > 1200 {
			body = body[:1200] + "\n... (truncated)"
		}
		fmt.Fprintf(w, "%s\n\n", body)
	}
}
