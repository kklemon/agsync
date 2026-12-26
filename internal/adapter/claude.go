package adapter

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/bundle"
	"github.com/agsync/agsync/internal/gitutil"
)

const (
	claudeMaxSidecarFileBytes  = 5 * 1024 * 1024  // 5 MiB per sidecar file
	claudeMaxSidecarTotalBytes = 25 * 1024 * 1024 // 25 MiB total sidecar files
)

// ClaudeAdapter discovers, exports, and restores Claude Code CLI sessions (~/.claude).
type ClaudeAdapter struct {
	baseDir string
}

// NewClaudeAdapter creates a Claude Code CLI adapter.
func NewClaudeAdapter(baseDir string) *ClaudeAdapter {
	if baseDir == "" {
		if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
			baseDir = env
		} else if h := homeDir(); h != "" {
			baseDir = filepath.Join(h, ".claude")
		}
	}
	return &ClaudeAdapter{baseDir: baseDir}
}

func (a *ClaudeAdapter) Name() string { return "claude" }

// EncodeClaudeProjectPath replicates Claude Code's project directory naming scheme
// (e.g. "/Users/alice/my_app" -> "-Users-alice-my-app").
func EncodeClaudeProjectPath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for _, r := range p {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func (a *ClaudeAdapter) Discover(repoRoot string) ([]Session, error) {
	projectsDir := filepath.Join(a.baseDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	rawRoot := filepath.Clean(repoRoot)
	canonRoot := gitutil.CanonicalPath(repoRoot)
	encodedRoots := dedupStrings([]string{
		EncodeClaudeProjectPath(rawRoot),
		EncodeClaudeProjectPath(canonRoot),
	})

	var sessions []Session
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dirName := ent.Name()
		// Fast filter: match exact encoded dir or subdirectory encoded dir (handling symlink aliases).
		exactOrSubdir := false
		for _, enc := range encodedRoots {
			if dirName == enc || strings.HasPrefix(dirName, enc+"-") {
				exactOrSubdir = true
				break
			}
		}
		if !exactOrSubdir {
			continue
		}
		projPath := filepath.Join(projectsDir, dirName)
		files, err := os.ReadDir(projPath)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			fullPath := filepath.Join(projPath, f.Name())
			sess, ok := a.inspectSessionFile(fullPath, canonRoot)
			if ok {
				sessions = append(sessions, sess)
			}
		}
	}
	return sessions, nil
}

type claudeLine struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionId"`
	CWD       string          `json:"cwd"`
	Timestamp string          `json:"timestamp"`
	AITitle   string          `json:"aiTitle"`
	IsMeta    bool            `json:"isMeta"`
	Message   json.RawMessage `json:"message"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type  string         `json:"type"`
	Text  string         `json:"text"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

func (a *ClaudeAdapter) inspectSessionFile(fullPath, repoRoot string) (Session, bool) {
	info, err := os.Stat(fullPath)
	if err != nil || info.Size() == 0 {
		return Session{}, false
	}

	f, err := os.Open(fullPath)
	if err != nil {
		return Session{}, false
	}
	defer f.Close()

	nativeID := strings.TrimSuffix(filepath.Base(fullPath), ".jsonl")
	var (
		matchedCWD   string
		aiTitle      string
		firstPrompt  string
		createdAt    time.Time
		updatedAt    time.Time
		touchedFiles []string
	)

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var cl claudeLine
		if err := json.Unmarshal(raw, &cl); err != nil {
			continue
		}
		if cl.SessionID != "" {
			nativeID = cl.SessionID
		}
		if cl.CWD != "" && matchedCWD == "" {
			matchedCWD = cl.CWD
		}
		if cl.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, cl.Timestamp); err == nil {
				if createdAt.IsZero() || ts.Before(createdAt) {
					createdAt = ts
				}
				if ts.After(updatedAt) {
					updatedAt = ts
				}
			}
		}
		switch cl.Type {
		case "ai-title":
			if cl.AITitle != "" {
				aiTitle = cl.AITitle
			}
		case "user":
			if firstPrompt == "" && !cl.IsMeta && len(cl.Message) > 0 {
				if txt := extractClaudeMessageText(cl.Message); txt != "" && !strings.HasPrefix(txt, "<") {
					firstPrompt = truncateTitle(txt, 100)
				}
			}
		case "assistant":
			if len(cl.Message) > 0 {
				for _, p := range extractClaudeTouchedFiles(cl.Message, repoRoot) {
					touchedFiles = append(touchedFiles, p)
				}
			}
		}
	}

	// Verify CWD if recorded in the JSONL (protects against path-encoding collisions
	// like "/foo/bar_baz" vs "/foo/bar-baz").
	if matchedCWD != "" && !matchesRepo(matchedCWD, repoRoot) {
		return Session{}, false
	}

	if updatedAt.IsZero() {
		updatedAt = info.ModTime().UTC()
	}
	if createdAt.IsZero() {
		createdAt = updatedAt
	}
	title := aiTitle
	if title == "" {
		title = firstPrompt
	}

	sidecarDir := strings.TrimSuffix(fullPath, ".jsonl")
	fp := fileStatFingerprint(fullPath)
	if sidecarInfo, err := os.Stat(sidecarDir); err == nil && sidecarInfo.IsDir() {
		fp += "|" + fileStatFingerprint(sidecarDir)
	}

	return Session{
		Agent:        a.Name(),
		NativeID:     nativeID,
		Title:        title,
		RepoRoot:     repoRoot,
		RawWorkspace: matchedCWD,
		CreatedAt:    createdAt.UTC(),
		UpdatedAt:    updatedAt.UTC(),
		SizeBytes:    info.Size(),
		SourcePath:   fullPath,
		TouchedFiles: dedupStrings(touchedFiles),
		Fingerprint:  fp,
	}, true
}

func extractClaudeMessageText(rawMsg json.RawMessage) string {
	var msg claudeMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil || len(msg.Content) == 0 {
		return ""
	}
	// Content can be a plain string or a list of typed blocks.
	var asStr string
	if err := json.Unmarshal(msg.Content, &asStr); err == nil {
		return strings.TrimSpace(asStr)
	}
	var blocks []claudeContentBlock
	if err := json.Unmarshal(msg.Content, &blocks); err == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, strings.TrimSpace(b.Text))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func extractClaudeTouchedFiles(rawMsg json.RawMessage, repoRoot string) []string {
	var msg claudeMessage
	if err := json.Unmarshal(rawMsg, &msg); err != nil || len(msg.Content) == 0 {
		return nil
	}
	var blocks []claudeContentBlock
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type != "tool_use" || b.Input == nil {
			continue
		}
		for _, key := range []string{"file_path", "path", "notebook_path"} {
			if v, ok := b.Input[key].(string); ok && v != "" {
				if rel, ok := relFileInRepo(v, repoRoot); ok {
					out = append(out, rel)
				}
			}
		}
	}
	return out
}

func (a *ClaudeAdapter) Export(sess Session) (*ExportResult, error) {
	rawBytes, err := os.ReadFile(sess.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("read claude session: %w", err)
	}

	canonical := parseClaudeCanonical(rawBytes)
	portableStr := replaceSessionPaths(string(rawBytes), sess.RepoRoot, sess.RawWorkspace, bundle.RepoRootToken)
	portableJSONL := []byte(portableStr)

	files := []bundle.FileEntry{
		{
			Path: "raw/session.jsonl",
			Data: portableJSONL,
			Mode: 0o600,
		},
	}

	// Include companion sidecar directory (<session-id>/subagents, tool-results) if present.
	sidecarDir := strings.TrimSuffix(sess.SourcePath, ".jsonl")
	if info, err := os.Stat(sidecarDir); err == nil && info.IsDir() {
		var sidecarTotal int64
		_ = filepath.WalkDir(sidecarDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return nil
			}
			fi, err := d.Info()
			if err != nil || fi.Size() > claudeMaxSidecarFileBytes || sidecarTotal+fi.Size() > claudeMaxSidecarTotalBytes {
				return nil
			}
			rel, err := filepath.Rel(sidecarDir, p)
			if err != nil {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			archPath := "raw/sidecar/" + filepath.ToSlash(rel)
			if bundle.IsTextFilePath(archPath) {
				data = []byte(replaceSessionPaths(string(data), sess.RepoRoot, sess.RawWorkspace, bundle.RepoRootToken))
			}
			files = append(files, bundle.FileEntry{
				Path: archPath,
				Data: data,
				Mode: 0o600,
			})
			sidecarTotal += int64(len(data))
			return nil
		})
	}

	manifest := bundle.Manifest{
		Agent:            a.Name(),
		NativeSessionID:  sess.NativeID,
		Title:            sess.Title,
		OriginalRepoRoot: sess.RepoRoot,
		CreatedAt:        sess.CreatedAt,
		UpdatedAt:        sess.UpdatedAt,
	}

	return &ExportResult{
		Manifest:  manifest,
		Canonical: canonical,
		Files:     files,
	}, nil
}

func parseClaudeCanonical(raw []byte) []bundle.CanonicalEvent {
	var events []bundle.CanonicalEvent
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var cl claudeLine
		if err := json.Unmarshal(line, &cl); err != nil {
			continue
		}
		var ts time.Time
		if cl.Timestamp != "" {
			ts, _ = time.Parse(time.RFC3339Nano, cl.Timestamp)
		}
		switch cl.Type {
		case "user":
			if cl.IsMeta {
				continue
			}
			txt := extractClaudeMessageText(cl.Message)
			if txt != "" {
				events = append(events, bundle.CanonicalEvent{
					Timestamp: ts,
					Role:      "user",
					Kind:      "message",
					Content:   txt,
				})
			}
		case "assistant":
			var msg claudeMessage
			if err := json.Unmarshal(cl.Message, &msg); err != nil {
				continue
			}
			var blocks []claudeContentBlock
			if err := json.Unmarshal(msg.Content, &blocks); err == nil {
				for _, b := range blocks {
					switch b.Type {
					case "text":
						if strings.TrimSpace(b.Text) != "" {
							events = append(events, bundle.CanonicalEvent{
								Timestamp: ts,
								Role:      "assistant",
								Kind:      "message",
								Model:     msg.Model,
								Content:   strings.TrimSpace(b.Text),
							})
						}
					case "tool_use":
						inBytes, _ := json.Marshal(b.Input)
						events = append(events, bundle.CanonicalEvent{
							Timestamp: ts,
							Role:      "assistant",
							Kind:      "tool_call",
							Name:      b.Name,
							Model:     msg.Model,
							Content:   string(inBytes),
						})
					}
				}
			} else if txt := extractClaudeMessageText(cl.Message); txt != "" {
				events = append(events, bundle.CanonicalEvent{
					Timestamp: ts,
					Role:      "assistant",
					Kind:      "message",
					Model:     msg.Model,
					Content:   txt,
				})
			}
		}
	}
	return events
}

func (a *ClaudeAdapter) Restore(b *bundle.UnpackedBundle, opts RestoreOptions) (*RestoreResult, error) {
	var rawSession []byte
	var sidecars []bundle.FileEntry
	for _, f := range b.Files {
		switch {
		case f.Path == "raw/session.jsonl":
			rawSession = f.Data
		case strings.HasPrefix(f.Path, "raw/sidecar/"):
			sidecars = append(sidecars, f)
		}
	}
	if len(rawSession) == 0 {
		return nil, fmt.Errorf("claude bundle missing raw/session.jsonl")
	}

	targetRoot := gitutil.CanonicalPath(opts.TargetRepoRoot)
	encodedTarget := EncodeClaudeProjectPath(targetRoot)
	projectDir := filepath.Join(a.baseDir, "projects", encodedTarget)

	nativeID := b.Manifest.NativeSessionID
	if nativeID == "" {
		return nil, fmt.Errorf("claude bundle missing native_session_id")
	}

	hydrated := []byte(bundle.ReplaceRepoRoot(string(rawSession), bundle.RepoRootToken, targetRoot))
	targetFile := filepath.Join(projectDir, nativeID+".jsonl")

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
			notes = "fast-forwarded local session (previous version backed up)"
		} else if bytes.HasPrefix(existing, hydrated) {
			return &RestoreResult{
				Agent:        a.Name(),
				NativeID:     nativeID,
				RestoredPath: targetFile,
				Skipped:      true,
				Notes:        "local session is already ahead of remote revision",
			}, nil
		} else {
			// Diverged local & remote transcripts: fork under a new session ID so neither is lost.
			sum := sha256.Sum256(hydrated)
			forkID := nativeID + "-sync-" + hex.EncodeToString(sum[:4])
			hydrated = bytes.ReplaceAll(hydrated, []byte(nativeID), []byte(forkID))
			nativeID = forkID
			targetFile = filepath.Join(projectDir, nativeID+".jsonl")
			forked = true
			notes = "local session diverged; restored remote copy as forked session ID"
		}
	}

	if err := writeFileAtomic(targetFile, hydrated, 0o600); err != nil {
		return nil, fmt.Errorf("write claude session: %w", err)
	}

	if len(sidecars) > 0 {
		sidecarBase := filepath.Join(projectDir, nativeID)
		for _, sc := range sidecars {
			rel := strings.TrimPrefix(sc.Path, "raw/sidecar/")
			dest := filepath.Join(sidecarBase, filepath.FromSlash(rel))
			data := sc.Data
			if bundle.IsTextFilePath(sc.Path) {
				data = []byte(bundle.ReplaceRepoRoot(string(data), bundle.RepoRootToken, targetRoot))
			}
			_ = writeFileAtomic(dest, data, 0o600)
		}
	}

	_ = a.ensureHistoryEntry(nativeID, targetRoot, b.Manifest.Title, b.Manifest.UpdatedAt)

	return &RestoreResult{
		Agent:        a.Name(),
		NativeID:     nativeID,
		RestoredPath: targetFile,
		Forked:       forked,
		Notes:        notes,
	}, nil
}

func (a *ClaudeAdapter) ensureHistoryEntry(sessionID, project, title string, ts time.Time) error {
	histPath := filepath.Join(a.baseDir, "history.jsonl")
	if existing, err := os.ReadFile(histPath); err == nil {
		if bytes.Contains(existing, []byte(`"`+sessionID+`"`)) && bytes.Contains(existing, []byte(`"`+project+`"`)) {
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
	entry := map[string]any{
		"display":        display,
		"pastedContents": map[string]any{},
		"timestamp":      ts.UnixMilli(),
		"project":        project,
		"sessionId":      sessionID,
	}
	line, err := json.Marshal(entry)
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
