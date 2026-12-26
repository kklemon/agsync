package adapter

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agsync/agsync/internal/bundle"
	"github.com/agsync/agsync/internal/gitutil"
)

var codexPatchFileRe = regexp.MustCompile(`\*\*\* (?:Update|Add|Delete) File: ([^\n\r]+)`)

// CodexAdapter discovers, exports, and restores OpenAI Codex CLI sessions (~/.codex).
type CodexAdapter struct {
	baseDir string
}

// NewCodexAdapter creates a Codex CLI adapter.
func NewCodexAdapter(baseDir string) *CodexAdapter {
	if baseDir == "" {
		if env := os.Getenv("CODEX_HOME"); env != "" {
			baseDir = env
		} else if h := homeDir(); h != "" {
			baseDir = filepath.Join(h, ".codex")
		}
	}
	return &CodexAdapter{baseDir: baseDir}
}

func (a *CodexAdapter) Name() string { return "codex" }

type codexEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMeta struct {
	ID                    string   `json:"id"`
	SessionID             string   `json:"session_id"`
	Timestamp             string   `json:"timestamp"`
	CWD                   string   `json:"cwd"`
	RuntimeWorkspaceRoots []string `json:"runtime_workspace_roots"`
	CLIVersion            string   `json:"cli_version"`
	ModelProvider         string   `json:"model_provider"`
	Source                string   `json:"source"`
}

type codexResponseItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    string          `json:"output"`
	Content   json.RawMessage `json:"content"`
}

type codexContentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexEventMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type codexIndexRow struct {
	ID         string `json:"id"`
	ThreadName string `json:"thread_name"`
	UpdatedAt  string `json:"updated_at"`
}

func (a *CodexAdapter) loadTitleIndex() map[string]string {
	out := make(map[string]string)
	p := filepath.Join(a.baseDir, "session_index.jsonl")
	f, err := os.Open(p)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var row codexIndexRow
		if err := json.Unmarshal(sc.Bytes(), &row); err == nil && row.ID != "" && row.ThreadName != "" {
			out[row.ID] = row.ThreadName
		}
	}
	return out
}

func (a *CodexAdapter) Discover(repoRoot string) ([]Session, error) {
	sessionsDir := filepath.Join(a.baseDir, "sessions")
	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		return nil, nil
	}

	canonRoot := gitutil.CanonicalPath(repoRoot)
	titles := a.loadTitleIndex()
	var sessions []Session

	err := filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") || !strings.HasPrefix(d.Name(), "rollout-") {
			return nil
		}
		sess, ok := a.inspectRolloutFile(path, canonRoot, titles)
		if ok {
			sessions = append(sessions, sess)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

func (a *CodexAdapter) inspectRolloutFile(fullPath, repoRoot string, titles map[string]string) (Session, bool) {
	info, err := os.Stat(fullPath)
	if err != nil || info.Size() == 0 {
		return Session{}, false
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return Session{}, false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)

	var (
		meta         codexSessionMeta
		matched      bool
		createdAt    time.Time
		updatedAt    time.Time
		firstUserMsg string
		touchedFiles []string
	)

	lineNum := 0
	for sc.Scan() {
		lineNum++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var env codexEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			if lineNum == 1 {
				return Session{}, false
			}
			continue
		}
		if env.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, env.Timestamp); err == nil {
				if createdAt.IsZero() || ts.Before(createdAt) {
					createdAt = ts
				}
				if ts.After(updatedAt) {
					updatedAt = ts
				}
			}
		}

		if env.Type == "session_meta" {
			if err := json.Unmarshal(env.Payload, &meta); err != nil {
				return Session{}, false
			}
			if matchesRepo(meta.CWD, repoRoot) {
				matched = true
			} else {
				for _, r := range meta.RuntimeWorkspaceRoots {
					if matchesRepo(r, repoRoot) {
						matched = true
						break
					}
				}
			}
			if !matched {
				// Fast exit after reading line 1!
				return Session{}, false
			}
			if meta.Timestamp != "" {
				if ts, err := time.Parse(time.RFC3339Nano, meta.Timestamp); err == nil && (createdAt.IsZero() || ts.Before(createdAt)) {
					createdAt = ts
				}
			}
			continue
		}

		// If line 1 wasn't session_meta and we haven't matched yet, keep checking first 5 lines then bail.
		if !matched {
			if lineNum >= 5 {
				return Session{}, false
			}
			continue
		}

		switch env.Type {
		case "event_msg":
			var ev codexEventMsg
			if err := json.Unmarshal(env.Payload, &ev); err == nil {
				if ev.Type == "user_message" && firstUserMsg == "" && strings.TrimSpace(ev.Message) != "" {
					firstUserMsg = truncateTitle(ev.Message, 100)
				}
			}
		case "response_item":
			var item codexResponseItem
			if err := json.Unmarshal(env.Payload, &item); err == nil {
				if item.Type == "message" && item.Role == "user" && firstUserMsg == "" {
					if txt := extractCodexContentText(item.Content); txt != "" && !strings.HasPrefix(txt, "<") && !strings.HasPrefix(txt, "# AGENTS.md") {
						firstUserMsg = truncateTitle(txt, 100)
					}
				}
				for _, p := range extractCodexTouchedFiles(item, repoRoot) {
					touchedFiles = append(touchedFiles, p)
				}
			}
		}
	}

	if !matched {
		return Session{}, false
	}

	nativeID := meta.ID
	if nativeID == "" {
		nativeID = meta.SessionID
	}
	if nativeID == "" {
		nativeID = strings.TrimSuffix(filepath.Base(fullPath), ".jsonl")
	}

	if updatedAt.IsZero() {
		updatedAt = info.ModTime().UTC()
	}
	if createdAt.IsZero() {
		createdAt = updatedAt
	}

	title := titles[nativeID]
	if title == "" {
		title = firstUserMsg
	}

	return Session{
		Agent:        a.Name(),
		NativeID:     nativeID,
		Title:        title,
		RepoRoot:     repoRoot,
		RawWorkspace: meta.CWD,
		CreatedAt:    createdAt.UTC(),
		UpdatedAt:    updatedAt.UTC(),
		SizeBytes:    info.Size(),
		SourcePath:   fullPath,
		TouchedFiles: dedupStrings(touchedFiles),
		Fingerprint:  fileStatFingerprint(fullPath),
	}, true
}

func extractCodexContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		return strings.TrimSpace(asStr)
	}
	var parts []codexContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var out []string
		for _, p := range parts {
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, strings.TrimSpace(p.Text))
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

func extractCodexTouchedFiles(item codexResponseItem, repoRoot string) []string {
	var out []string
	// Extract from apply_patch payloads
	for _, blob := range []string{item.Input, item.Arguments} {
		if blob == "" {
			continue
		}
		for _, m := range codexPatchFileRe.FindAllStringSubmatch(blob, -1) {
			if len(m) > 1 {
				if rel, ok := relFileInRepo(strings.TrimSpace(m[1]), repoRoot); ok {
					out = append(out, rel)
				}
			}
		}
		if strings.HasPrefix(strings.TrimSpace(blob), "{") {
			var args map[string]any
			if err := json.Unmarshal([]byte(blob), &args); err == nil {
				for _, k := range []string{"file_path", "path"} {
					if v, ok := args[k].(string); ok {
						if rel, ok := relFileInRepo(v, repoRoot); ok {
							out = append(out, rel)
						}
					}
				}
			}
		}
	}
	return out
}

func (a *CodexAdapter) Export(sess Session) (*ExportResult, error) {
	rawBytes, err := os.ReadFile(sess.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("read codex rollout: %w", err)
	}

	sessionsDir := filepath.Join(a.baseDir, "sessions")
	relPath, err := filepath.Rel(sessionsDir, sess.SourcePath)
	if err != nil || strings.HasPrefix(relPath, "..") {
		relPath = filepath.Join(
			sess.CreatedAt.UTC().Format("2006/01/02"),
			filepath.Base(sess.SourcePath),
		)
	}

	meta := extractCodexMeta(rawBytes)
	canonical := parseCodexCanonical(rawBytes)
	portable := []byte(replaceSessionPaths(string(rawBytes), sess.RepoRoot, sess.RawWorkspace, bundle.RepoRootToken))

	extra := map[string]string{}
	if meta.CLIVersion != "" {
		extra["cli_version"] = meta.CLIVersion
	}
	if meta.ModelProvider != "" {
		extra["model_provider"] = meta.ModelProvider
	}
	if meta.Source != "" {
		extra["source"] = meta.Source
	}

	manifest := bundle.Manifest{
		Agent:            a.Name(),
		NativeSessionID:  sess.NativeID,
		Title:            sess.Title,
		OriginalRepoRoot: sess.RepoRoot,
		OriginalRelPath:  filepath.ToSlash(relPath),
		CreatedAt:        sess.CreatedAt,
		UpdatedAt:        sess.UpdatedAt,
		Extra:            extra,
	}

	return &ExportResult{
		Manifest:  manifest,
		Canonical: canonical,
		Files: []bundle.FileEntry{
			{
				Path: "raw/rollout.jsonl",
				Data: portable,
				Mode: 0o600,
			},
		},
	}, nil
}

func extractCodexMeta(raw []byte) codexSessionMeta {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for i := 0; i < 5 && sc.Scan(); i++ {
		var env codexEnvelope
		if err := json.Unmarshal(sc.Bytes(), &env); err == nil && env.Type == "session_meta" {
			var m codexSessionMeta
			_ = json.Unmarshal(env.Payload, &m)
			return m
		}
	}
	return codexSessionMeta{}
}

func parseCodexCanonical(raw []byte) []bundle.CanonicalEvent {
	var events []bundle.CanonicalEvent
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var env codexEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			continue
		}
		var ts time.Time
		if env.Timestamp != "" {
			ts, _ = time.Parse(time.RFC3339Nano, env.Timestamp)
		}
		switch env.Type {
		case "response_item":
			var item codexResponseItem
			if err := json.Unmarshal(env.Payload, &item); err != nil {
				continue
			}
			switch item.Type {
			case "message":
				if item.Role != "user" && item.Role != "assistant" {
					continue
				}
				txt := extractCodexContentText(item.Content)
				if txt == "" || strings.HasPrefix(txt, "# AGENTS.md") || strings.HasPrefix(txt, "<environment_context>") {
					continue
				}
				events = append(events, bundle.CanonicalEvent{
					Timestamp: ts,
					Role:      item.Role,
					Kind:      "message",
					Content:   txt,
				})
			case "function_call", "custom_tool_call":
				payload := item.Arguments
				if payload == "" {
					payload = item.Input
				}
				events = append(events, bundle.CanonicalEvent{
					Timestamp: ts,
					Role:      "assistant",
					Kind:      "tool_call",
					Name:      item.Name,
					Content:   payload,
				})
			}
		}
	}
	return events
}

func (a *CodexAdapter) Restore(b *bundle.UnpackedBundle, opts RestoreOptions) (*RestoreResult, error) {
	var rawRollout []byte
	for _, f := range b.Files {
		if f.Path == "raw/rollout.jsonl" {
			rawRollout = f.Data
			break
		}
	}
	if len(rawRollout) == 0 {
		return nil, fmt.Errorf("codex bundle missing raw/rollout.jsonl")
	}

	targetRoot := gitutil.CanonicalPath(opts.TargetRepoRoot)
	nativeID := b.Manifest.NativeSessionID
	if nativeID == "" {
		return nil, fmt.Errorf("codex bundle missing native_session_id")
	}

	relPath := b.Manifest.OriginalRelPath
	if relPath == "" {
		ts := b.Manifest.CreatedAt
		if ts.IsZero() {
			ts = time.Now().UTC()
		}
		relPath = fmt.Sprintf("%s/rollout-%s-%s.jsonl", ts.UTC().Format("2006/01/02"), ts.UTC().Format("2006-01-02T15-04-05"), nativeID)
	}
	targetFile := filepath.Join(a.baseDir, "sessions", filepath.FromSlash(relPath))
	hydrated := []byte(bundle.ReplaceRepoRoot(string(rawRollout), bundle.RepoRootToken, targetRoot))

	forked := false
	notes := ""

	if existing, err := os.ReadFile(targetFile); err == nil {
		if bytes.Equal(existing, hydrated) {
			return &RestoreResult{
				Agent:        a.Name(),
				NativeID:     nativeID,
				RestoredPath: targetFile,
				Skipped:      true,
				Notes:        "already up to date locally",
			}, nil
		}
		if opts.Force || bytes.HasPrefix(hydrated, existing) {
			_ = writeFileAtomic(targetFile+".agsync-bak", existing, 0o600)
			notes = "fast-forwarded local rollout (previous version backed up)"
		} else if bytes.HasPrefix(existing, hydrated) {
			return &RestoreResult{
				Agent:        a.Name(),
				NativeID:     nativeID,
				RestoredPath: targetFile,
				Skipped:      true,
				Notes:        "local rollout is already ahead of remote revision",
			}, nil
		} else {
			sum := sha256.Sum256(hydrated)
			forkID := nativeID + "-sync-" + hex.EncodeToString(sum[:4])
			hydrated = bytes.ReplaceAll(hydrated, []byte(nativeID), []byte(forkID))
			ext := filepath.Ext(targetFile)
			targetFile = strings.TrimSuffix(targetFile, ext) + "-sync-" + hex.EncodeToString(sum[:4]) + ext
			nativeID = forkID
			forked = true
			notes = "local rollout diverged; restored remote copy as forked session ID"
		}
	}

	if err := writeFileAtomic(targetFile, hydrated, 0o600); err != nil {
		return nil, fmt.Errorf("write codex rollout: %w", err)
	}

	_ = a.upsertSessionIndex(nativeID, b.Manifest.Title, b.Manifest.UpdatedAt)
	if err := a.upsertStateDB(nativeID, targetFile, targetRoot, b.Manifest); err != nil {
		if notes != "" {
			notes += "; "
		}
		notes += fmt.Sprintf("state_5.sqlite skipped: %v", err)
	}

	return &RestoreResult{
		Agent:        a.Name(),
		NativeID:     nativeID,
		RestoredPath: targetFile,
		Forked:       forked,
		Notes:        notes,
	}, nil
}

func (a *CodexAdapter) upsertSessionIndex(id, title string, updatedAt time.Time) error {
	idxPath := filepath.Join(a.baseDir, "session_index.jsonl")
	if existing, err := os.ReadFile(idxPath); err == nil {
		if bytes.Contains(existing, []byte(`"id":"`+id+`"`)) {
			return nil
		}
	}
	if err := os.MkdirAll(a.baseDir, 0o700); err != nil {
		return err
	}
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	if title == "" {
		title = "Restored Codex session"
	}
	line, err := json.Marshal(codexIndexRow{
		ID:         id,
		ThreadName: title,
		UpdatedAt:  updatedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(idxPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func (a *CodexAdapter) upsertStateDB(id, rolloutPath, cwd string, m bundle.Manifest) error {
	dbPath := filepath.Join(a.baseDir, "state_5.sqlite")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(2000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	createdAt := m.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := m.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	title := m.Title
	if title == "" {
		title = "Restored Codex session"
	}
	source := m.Extra["source"]
	if source == "" {
		source = "cli"
	}
	provider := m.Extra["model_provider"]
	if provider == "" {
		provider = "openai"
	}
	cliVer := m.Extra["cli_version"]

	_, err = db.Exec(`
		INSERT INTO threads (id, rollout_path, created_at, updated_at, source, model_provider, cwd, title, sandbox_policy, approval_mode, cli_version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '{"type":"read-only"}', 'on-request', ?)
		ON CONFLICT(id) DO UPDATE SET
			rollout_path = excluded.rollout_path,
			updated_at = excluded.updated_at,
			cwd = excluded.cwd,
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE threads.title END`,
		id, rolloutPath, createdAt.Unix(), updatedAt.Unix(), source, provider, cwd, title, cliVer,
	)
	return err
}
