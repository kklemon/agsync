package adapter

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/bundle"
	"github.com/agsync/agsync/internal/gitutil"
)

// Session describes a coding agent session discovered on the local machine.
type Session struct {
	Agent        string
	NativeID     string
	Title        string
	RepoRoot     string
	RawWorkspace string // original workspace path recorded by the agent (may differ from RepoRoot via symlinks)
	CreatedAt    time.Time
	UpdatedAt    time.Time
	SizeBytes    int64
	SourcePath   string
	TouchedFiles []string
	Fingerprint  string
}

// ExportResult is the portable representation produced by an adapter.
type ExportResult struct {
	Manifest  bundle.Manifest
	Canonical []bundle.CanonicalEvent
	Files     []bundle.FileEntry
}

// RestoreOptions configures how a pulled bundle is hydrated into a local agent.
type RestoreOptions struct {
	TargetRepoRoot string
	Force          bool
}

// RestoreResult reports what happened during Restore.
type RestoreResult struct {
	Agent        string
	NativeID     string
	RestoredPath string
	Forked       bool
	Skipped      bool
	Notes        string
}

// Adapter integrates a specific coding agent CLI with agsync.
type Adapter interface {
	Name() string
	Discover(repoRoot string) ([]Session, error)
	Export(sess Session) (*ExportResult, error)
	Restore(b *bundle.UnpackedBundle, opts RestoreOptions) (*RestoreResult, error)
}

// DirOverrides allows overriding default agent home directories (for config or testing).
type DirOverrides struct {
	ClaudeDir      string
	CodexDir       string
	AntigravityDir string
}

// Registry manages all supported coding agent adapters.
type Registry struct {
	adapters []Adapter
	byName   map[string]Adapter
}

// DefaultRegistry returns a Registry wired with Claude Code, Codex, and Antigravity CLI adapters.
func DefaultRegistry(overrides DirOverrides) *Registry {
	list := []Adapter{
		NewClaudeAdapter(overrides.ClaudeDir),
		NewCodexAdapter(overrides.CodexDir),
		NewAntigravityAdapter(overrides.AntigravityDir),
	}
	return NewRegistry(list...)
}

// NewRegistry creates a Registry from explicit adapter instances.
func NewRegistry(adapters ...Adapter) *Registry {
	m := make(map[string]Adapter, len(adapters))
	for _, a := range adapters {
		m[a.Name()] = a
	}
	return &Registry{adapters: adapters, byName: m}
}

// Get returns an adapter by name ("claude", "codex", "antigravity").
func (r *Registry) Get(name string) (Adapter, bool) {
	a, ok := r.byName[strings.ToLower(strings.TrimSpace(name))]
	return a, ok
}

// All returns all registered adapters in deterministic order.
func (r *Registry) All() []Adapter {
	return r.adapters
}

// DiscoverAll discovers sessions matching repoRoot across all enabled adapters.
// If onlyAgents is non-empty, only those adapter names are queried.
func (r *Registry) DiscoverAll(repoRoot string, onlyAgents []string) ([]Session, []error) {
	filter := make(map[string]bool, len(onlyAgents))
	for _, a := range onlyAgents {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			filter[a] = true
		}
	}

	canonRoot := gitutil.CanonicalPath(repoRoot)
	var sessions []Session
	var errs []error
	for _, a := range r.adapters {
		if len(filter) > 0 && !filter[a.Name()] {
			continue
		}
		found, err := a.Discover(canonRoot)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
			continue
		}
		sessions = append(sessions, found...)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})
	return sessions, errs
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// matchesRepo returns true if candidatePath equals repoRoot or is inside repoRoot.
func matchesRepo(candidatePath, repoRoot string) bool {
	if candidatePath == "" || repoRoot == "" {
		return false
	}
	cand := gitutil.CanonicalPath(candidatePath)
	root := gitutil.CanonicalPath(repoRoot)
	if cand == root {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(cand, root+sep)
}

// relFileInRepo normalizes filePath to a clean slash-separated path relative to repoRoot.
func relFileInRepo(filePath, repoRoot string) (string, bool) {
	if filePath == "" || repoRoot == "" {
		return "", false
	}
	if !filepath.IsAbs(filePath) {
		clean := filepath.ToSlash(filepath.Clean(filePath))
		if strings.HasPrefix(clean, "../") || clean == ".." || clean == "." {
			return "", false
		}
		return clean, true
	}
	cand := gitutil.CanonicalPath(filePath)
	root := gitutil.CanonicalPath(repoRoot)
	rel, err := filepath.Rel(root, cand)
	if err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
		return filepath.ToSlash(rel), true
	}
	// If candidate doesn't exist on disk (e.g. deleted or mentioned file under a symlinked root),
	// resolve symlinks on its parent directory chain or compare cleaned paths directly.
	if resolvedParent := resolveExistingPrefix(filePath); resolvedParent != filePath {
		if rel2, err2 := filepath.Rel(root, resolvedParent); err2 == nil && !strings.HasPrefix(rel2, "..") && rel2 != "." {
			return filepath.ToSlash(rel2), true
		}
	}
	return "", false
}

func resolveExistingPrefix(p string) string {
	clean := filepath.Clean(p)
	var tail []string
	cur := clean
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// replaceSessionPaths replaces both the canonical repo root and any symlink/raw workspace path
// recorded by the agent with token so exported transcripts are portable across machines.
func replaceSessionPaths(text, repoRoot, rawWorkspace, token string) string {
	out := text
	// Replace longer path first to avoid partial replacement if one is a prefix of the other.
	p1, p2 := repoRoot, rawWorkspace
	if len(p2) > len(p1) {
		p1, p2 = p2, p1
	}
	if p1 != "" {
		out = bundle.ReplaceRepoRoot(out, p1, token)
	}
	if p2 != "" && p2 != p1 {
		out = bundle.ReplaceRepoRoot(out, p2, token)
	}
	return out
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func truncateTitle(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}

func fileStatFingerprint(paths ...string) string {
	var parts []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%d", filepath.Base(p), info.Size(), info.ModTime().UnixNano()))
	}
	return strings.Join(parts, "|")
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agsync-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
