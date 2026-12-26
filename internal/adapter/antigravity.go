package adapter

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agsync/agsync/internal/bundle"
	"github.com/agsync/agsync/internal/gitutil"
)

const (
	agMaxBrainFileBytes  = 5 * 1024 * 1024  // 5 MiB per brain file
	agMaxBrainTotalBytes = 25 * 1024 * 1024 // 25 MiB total brain artifacts/logs
)

var agAbsPathRe = regexp.MustCompile(`(/[A-Za-z0-9._@+-]+(?:/[A-Za-z0-9._@+-]+)+)`)

// AntigravityAdapter discovers, exports, and restores Antigravity CLI sessions (~/.gemini/antigravity-cli).
type AntigravityAdapter struct {
	baseDir string
}

// NewAntigravityAdapter creates an Antigravity CLI adapter.
func NewAntigravityAdapter(baseDir string) *AntigravityAdapter {
	if baseDir == "" {
		if env := os.Getenv("ANTIGRAVITY_CLI_DIR"); env != "" {
			baseDir = env
		} else if h := homeDir(); h != "" {
			baseDir = filepath.Join(h, ".gemini", "antigravity-cli")
		}
	}
	return &AntigravityAdapter{baseDir: baseDir}
}

func (a *AntigravityAdapter) Name() string { return "antigravity" }

type agHistoryEntry struct {
	Display        string `json:"display"`
	Timestamp      int64  `json:"timestamp"`
	Workspace      string `json:"workspace"`
	ConversationID string `json:"conversationId"`
}

type agTranscriptLine struct {
	StepIndex int    `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	Status    string `json:"status"`
	Model     string `json:"model"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
}

func (a *AntigravityAdapter) Discover(repoRoot string) ([]Session, error) {
	if _, err := os.Stat(a.baseDir); os.IsNotExist(err) {
		return nil, nil
	}

	canonRoot := gitutil.CanonicalPath(repoRoot)
	byID := make(map[string]Session)

	// 1. Primary source: conversation_summaries.db
	if err := a.discoverFromSummariesDB(canonRoot, byID); err != nil && !os.IsNotExist(err) {
		// Non-fatal: fall through to history.jsonl so discovery remains resilient.
	}

	// 2. Secondary source: history.jsonl (catches very fresh conversations or installations without summary DB)
	a.discoverFromHistoryJSONL(canonRoot, byID)

	out := make([]Session, 0, len(byID))
	for _, sess := range byID {
		out = append(out, sess)
	}
	return out, nil
}

func (a *AntigravityAdapter) discoverFromSummariesDB(repoRoot string, out map[string]Session) error {
	dbPath := filepath.Join(a.baseDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return err
	}
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(2000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	rows, err := db.Query(`
		SELECT conversation_id, title, preview, step_count, last_modified_time, workspace_uris, status
		FROM conversation_summaries
		WHERE non_top_level = 0
		ORDER BY last_modified_time DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id, title, preview, modStr, urisJSON, status string
			stepCount                                    int
		)
		if err := rows.Scan(&id, &title, &preview, &stepCount, &modStr, &urisJSON, &status); err != nil {
			continue
		}
		matchedWS, ok := agWorkspaceMatchPath(urisJSON, repoRoot)
		if !ok {
			continue
		}
		convDB := filepath.Join(a.baseDir, "conversations", id+".db")
		info, err := os.Stat(convDB)
		if err != nil {
			continue
		}

		updatedAt := parseSQLiteTime(modStr)
		if updatedAt.IsZero() {
			updatedAt = info.ModTime().UTC()
		}
		if title == "" {
			title = truncateTitle(preview, 100)
		}

		transcriptPath := filepath.Join(a.baseDir, "brain", id, ".system_generated", "logs", "transcript.jsonl")
		createdAt, touched := inspectAGTranscript(transcriptPath, repoRoot)
		if createdAt.IsZero() {
			createdAt = updatedAt
		}

		fp := fileStatFingerprint(convDB, convDB+"-wal", transcriptPath)
		out[id] = Session{
			Agent:        a.Name(),
			NativeID:     id,
			Title:        title,
			RepoRoot:     repoRoot,
			RawWorkspace: matchedWS,
			CreatedAt:    createdAt.UTC(),
			UpdatedAt:    updatedAt.UTC(),
			SizeBytes:    info.Size(),
			SourcePath:   convDB,
			TouchedFiles: touched,
			Fingerprint:  fp,
		}
	}
	return rows.Err()
}

func (a *AntigravityAdapter) discoverFromHistoryJSONL(repoRoot string, out map[string]Session) {
	histPath := filepath.Join(a.baseDir, "history.jsonl")
	f, err := os.Open(histPath)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var h agHistoryEntry
		if err := json.Unmarshal(sc.Bytes(), &h); err != nil || h.ConversationID == "" {
			continue
		}
		if !matchesRepo(h.Workspace, repoRoot) {
			continue
		}
		if _, exists := out[h.ConversationID]; exists {
			continue
		}
		convDB := filepath.Join(a.baseDir, "conversations", h.ConversationID+".db")
		info, err := os.Stat(convDB)
		if err != nil {
			continue
		}
		ts := time.UnixMilli(h.Timestamp).UTC()
		if h.Timestamp == 0 {
			ts = info.ModTime().UTC()
		}
		transcriptPath := filepath.Join(a.baseDir, "brain", h.ConversationID, ".system_generated", "logs", "transcript.jsonl")
		createdAt, touched := inspectAGTranscript(transcriptPath, repoRoot)
		if createdAt.IsZero() {
			createdAt = ts
		}
		out[h.ConversationID] = Session{
			Agent:        a.Name(),
			NativeID:     h.ConversationID,
			Title:        truncateTitle(h.Display, 100),
			RepoRoot:     repoRoot,
			RawWorkspace: h.Workspace,
			CreatedAt:    createdAt.UTC(),
			UpdatedAt:    info.ModTime().UTC(),
			SizeBytes:    info.Size(),
			SourcePath:   convDB,
			TouchedFiles: touched,
			Fingerprint:  fileStatFingerprint(convDB, convDB+"-wal", transcriptPath),
		}
	}
}

func agWorkspaceMatchPath(urisJSON, repoRoot string) (string, bool) {
	var uris []string
	if err := json.Unmarshal([]byte(urisJSON), &uris); err != nil {
		return "", false
	}
	for _, raw := range uris {
		p := raw
		if strings.HasPrefix(raw, "file://") {
			if u, err := url.Parse(raw); err == nil && u.Path != "" {
				p = u.Path
			} else {
				p = strings.TrimPrefix(raw, "file://")
			}
		}
		if matchesRepo(p, repoRoot) {
			return p, true
		}
	}
	return "", false
}

func parseSQLiteTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func inspectAGTranscript(transcriptPath, repoRoot string) (time.Time, []string) {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return time.Time{}, nil
	}
	defer f.Close()

	var createdAt time.Time
	var touched []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var tl agTranscriptLine
		if err := json.Unmarshal(sc.Bytes(), &tl); err != nil {
			continue
		}
		if createdAt.IsZero() && tl.CreatedAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, tl.CreatedAt); err == nil {
				createdAt = ts
			}
		}
		if tl.Content != "" {
			for _, m := range agAbsPathRe.FindAllString(tl.Content, -1) {
				if rel, ok := relFileInRepo(m, repoRoot); ok {
					touched = append(touched, rel)
				}
			}
		}
	}
	return createdAt, dedupStrings(touched)
}

func (a *AntigravityAdapter) Export(sess Session) (*ExportResult, error) {
	// Snapshot the conversation SQLite DB cleanly via read-only VACUUM INTO so live
	// WAL-mode sessions export consistently without interrupting Antigravity CLI.
	dbBytes, err := snapshotSQLiteReadOnly(sess.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("snapshot antigravity conversation db: %w", err)
	}

	files := []bundle.FileEntry{
		{
			Path: "raw/conversation.db",
			Data: dbBytes,
			Mode: 0o600,
		},
	}

	annotPath := filepath.Join(a.baseDir, "annotations", sess.NativeID+".pbtxt")
	if data, err := os.ReadFile(annotPath); err == nil {
		files = append(files, bundle.FileEntry{
			Path: "raw/annotation.pbtxt",
			Data: []byte(replaceSessionPaths(string(data), sess.RepoRoot, sess.RawWorkspace, bundle.RepoRootToken)),
			Mode: 0o600,
		})
	}

	var canonical []bundle.CanonicalEvent
	brainDir := filepath.Join(a.baseDir, "brain", sess.NativeID)
	if info, err := os.Stat(brainDir); err == nil && info.IsDir() {
		var total int64
		_ = filepath.WalkDir(brainDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(brainDir, p)
			if err != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			// Skip volatile lock files and bulky per-step dumps (the SQLite DB + transcript hold full state).
			if strings.HasSuffix(relSlash, ".lock") || strings.HasPrefix(relSlash, ".system_generated/steps/") {
				return nil
			}
			fi, err := d.Info()
			if err != nil || fi.Size() > agMaxBrainFileBytes || total+fi.Size() > agMaxBrainTotalBytes {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			if relSlash == ".system_generated/logs/transcript.jsonl" {
				canonical = parseAGCanonical(data)
			}
			archPath := "raw/brain/" + relSlash
			if bundle.IsTextFilePath(archPath) {
				data = []byte(replaceSessionPaths(string(data), sess.RepoRoot, sess.RawWorkspace, bundle.RepoRootToken))
			}
			files = append(files, bundle.FileEntry{
				Path: archPath,
				Data: data,
				Mode: 0o600,
			})
			total += int64(len(data))
			return nil
		})
	}

	extra := map[string]string{}
	if stepCount := len(canonical); stepCount > 0 {
		extra["step_count"] = strconv.Itoa(stepCount)
	}

	manifest := bundle.Manifest{
		Agent:            a.Name(),
		NativeSessionID:  sess.NativeID,
		Title:            sess.Title,
		OriginalRepoRoot: sess.RepoRoot,
		CreatedAt:        sess.CreatedAt,
		UpdatedAt:        sess.UpdatedAt,
		Extra:            extra,
	}

	return &ExportResult{
		Manifest:  manifest,
		Canonical: canonical,
		Files:     files,
	}, nil
}

func snapshotSQLiteReadOnly(srcPath string) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "agsync-ag-snap-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	snapPath := filepath.Join(tmpDir, "snapshot.db")
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(3000)", srcPath)
	db, err := sql.Open("sqlite", dsn)
	if err == nil {
		_, vacErr := db.Exec(`VACUUM INTO ?`, snapPath)
		_ = db.Close()
		if vacErr == nil {
			return os.ReadFile(snapPath)
		}
	}
	// Fallback if file is not a WAL SQLite DB (e.g., synthetic test fixture).
	return os.ReadFile(srcPath)
}

func parseAGCanonical(raw []byte) []bundle.CanonicalEvent {
	var events []bundle.CanonicalEvent
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var tl agTranscriptLine
		if err := json.Unmarshal(line, &tl); err != nil {
			continue
		}
		ts, _ := time.Parse(time.RFC3339Nano, tl.CreatedAt)
		content := strings.TrimSpace(tl.Content)
		content = strings.TrimPrefix(content, "<USER_REQUEST>\n")
		content = strings.TrimSuffix(content, "\n</USER_REQUEST>")
		if content == "" {
			continue
		}
		role := "assistant"
		kind := "message"
		switch {
		case tl.Type == "USER_INPUT" || tl.Source == "USER_EXPLICIT":
			role = "user"
			kind = "message"
		case tl.Type == "PLANNER_RESPONSE":
			role = "assistant"
			kind = "message"
		default:
			role = "tool"
			kind = "tool_result"
		}
		events = append(events, bundle.CanonicalEvent{
			Timestamp: ts,
			Role:      role,
			Kind:      kind,
			Model:     tl.Model,
			Content:   content,
		})
	}
	return events
}

func (a *AntigravityAdapter) Restore(b *bundle.UnpackedBundle, opts RestoreOptions) (*RestoreResult, error) {
	var rawDB []byte
	var rawAnnot []byte
	var brainFiles []bundle.FileEntry

	for _, f := range b.Files {
		switch {
		case f.Path == "raw/conversation.db":
			rawDB = f.Data
		case f.Path == "raw/annotation.pbtxt":
			rawAnnot = f.Data
		case strings.HasPrefix(f.Path, "raw/brain/"):
			brainFiles = append(brainFiles, f)
		}
	}
	if len(rawDB) == 0 {
		return nil, fmt.Errorf("antigravity bundle missing raw/conversation.db")
	}

	nativeID := b.Manifest.NativeSessionID
	if nativeID == "" {
		return nil, fmt.Errorf("antigravity bundle missing native_session_id")
	}
	targetRoot := gitutil.CanonicalPath(opts.TargetRepoRoot)

	// Guard against overwriting a live Antigravity conversation currently open on this machine.
	lockPath := filepath.Join(a.baseDir, "presence", nativeID+".lock")
	if _, err := os.Stat(lockPath); err == nil && !opts.Force {
		return &RestoreResult{
			Agent:        a.Name(),
			NativeID:     nativeID,
			RestoredPath: filepath.Join(a.baseDir, "conversations", nativeID+".db"),
			Skipped:      true,
			Notes:        "conversation appears active (presence lock exists); close it or pass --force",
		}, nil
	}

	convDBPath := filepath.Join(a.baseDir, "conversations", nativeID+".db")
	notes := ""
	if existing, err := os.ReadFile(convDBPath); err == nil {
		if bytes.Equal(existing, rawDB) {
			return &RestoreResult{
				Agent:        a.Name(),
				NativeID:     nativeID,
				RestoredPath: convDBPath,
				Skipped:      true,
				Notes:        "already up to date locally",
			}, nil
		}
		_ = writeFileAtomic(convDBPath+".agsync-bak", existing, 0o600)
		notes = "replaced local conversation DB (previous version backed up)"
	}

	// Remove stale WAL/SHM side files before writing the self-contained snapshot.
	_ = os.Remove(convDBPath + "-wal")
	_ = os.Remove(convDBPath + "-shm")
	if err := writeFileAtomic(convDBPath, rawDB, 0o600); err != nil {
		return nil, fmt.Errorf("write antigravity conversation db: %w", err)
	}

	if len(rawAnnot) > 0 {
		annotDest := filepath.Join(a.baseDir, "annotations", nativeID+".pbtxt")
		hydratedAnnot := []byte(bundle.ReplaceRepoRoot(string(rawAnnot), bundle.RepoRootToken, targetRoot))
		_ = writeFileAtomic(annotDest, hydratedAnnot, 0o644)
	}

	if len(brainFiles) > 0 {
		brainDestRoot := filepath.Join(a.baseDir, "brain", nativeID)
		for _, bf := range brainFiles {
			rel := strings.TrimPrefix(bf.Path, "raw/brain/")
			dest := filepath.Join(brainDestRoot, filepath.FromSlash(rel))
			data := bf.Data
			if bundle.IsTextFilePath(bf.Path) {
				data = []byte(bundle.ReplaceRepoRoot(string(data), bundle.RepoRootToken, targetRoot))
			}
			_ = writeFileAtomic(dest, data, 0o644)
		}
	}

	if err := a.upsertSummaryDB(nativeID, targetRoot, b.Manifest); err != nil {
		if notes != "" {
			notes += "; "
		}
		notes += fmt.Sprintf("conversation_summaries.db skipped: %v", err)
	}
	_ = a.ensureHistoryEntry(nativeID, targetRoot, b.Manifest.Title, b.Manifest.UpdatedAt)

	return &RestoreResult{
		Agent:        a.Name(),
		NativeID:     nativeID,
		RestoredPath: convDBPath,
		Notes:        notes,
	}, nil
}

func (a *AntigravityAdapter) upsertSummaryDB(id, targetRoot string, m bundle.Manifest) error {
	dbPath := filepath.Join(a.baseDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(2000)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	urisJSON, _ := json.Marshal([]string{"file://" + targetRoot})
	modTime := m.UpdatedAt
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	modStr := modTime.UTC().Format("2006-01-02 15:04:05.999999+00:00")
	stepCount, _ := strconv.Atoi(m.Extra["step_count"])
	title := m.Title
	if title == "" {
		title = "Restored Antigravity session"
	}

	_, err = db.Exec(`
		INSERT INTO conversation_summaries
			(conversation_id, title, preview, step_count, last_modified_time, workspace_uris, status, last_user_input_time, app_data_dir, non_top_level)
		VALUES (?, ?, ?, ?, ?, ?, 'CASCADE_RUN_STATUS_IDLE', ?, 'antigravity-cli', 0)
		ON CONFLICT(conversation_id) DO UPDATE SET
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE conversation_summaries.title END,
			workspace_uris = excluded.workspace_uris,
			last_modified_time = excluded.last_modified_time`,
		id, title, title, stepCount, modStr, string(urisJSON), modStr,
	)
	return err
}

func (a *AntigravityAdapter) ensureHistoryEntry(id, workspace, title string, ts time.Time) error {
	histPath := filepath.Join(a.baseDir, "history.jsonl")
	if existing, err := os.ReadFile(histPath); err == nil {
		if bytes.Contains(existing, []byte(`"`+id+`"`)) && bytes.Contains(existing, []byte(`"`+workspace+`"`)) {
			return nil
		}
	}
	if err := os.MkdirAll(a.baseDir, 0o700); err != nil {
		return err
	}
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	display := title
	if display == "" {
		display = "(restored by agsync)"
	}
	line, err := json.Marshal(agHistoryEntry{
		Display:        display,
		Timestamp:      ts.UnixMilli(),
		Workspace:      workspace,
		ConversationID: id,
	})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(histPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}
