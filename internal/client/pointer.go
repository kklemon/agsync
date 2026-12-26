package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/gitutil"
)

const (
	TrailerKey = "Agsync-Session"
	RefsSubdir = ".agsync/refs"
)

// Pointer represents a remote session reference stored in a Git repository.
type Pointer struct {
	Ref       string
	Revision  string
	Source    string // "trailer" or "file"
	CommitSHA string
}

// FilePointer is the minimal, opaque JSON format committed under .agsync/refs/<ref>.json
// when pointer_mode == "file". It intentionally omits prompts, titles, agent names, and authors.
type FilePointer struct {
	Version   int       `json:"version"`
	Ref       string    `json:"ref"`
	Revision  string    `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WriteFilePointer writes .agsync/refs/<ref>.json and returns its repo-relative path.
func WriteFilePointer(repoRoot, ref, revID string) (string, error) {
	relPath := filepath.Join(RefsSubdir, ref+".json")
	fullPath := filepath.Join(repoRoot, relPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return "", err
	}
	fp := FilePointer{
		Version:   1,
		Ref:       ref,
		Revision:  revID,
		UpdatedAt: time.Now().UTC().Truncate(time.Second),
	}
	data, err := json.MarshalIndent(fp, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		return "", err
	}
	return filepath.ToSlash(relPath), nil
}

// DiscoverRepoPointers collects session pointers from both git commit trailers and .agsync/refs/*.json.
func DiscoverRepoPointers(repoRoot, revRange string) ([]Pointer, error) {
	byKey := make(map[string]Pointer)
	order := make([]string, 0)

	add := func(p Pointer) {
		key := p.Ref + "@" + p.Revision
		if _, exists := byKey[key]; !exists {
			byKey[key] = p
			order = append(order, key)
		}
	}

	// 1. Scan commit trailers (newest commit first via git log)
	trailers, err := gitutil.ScanTrailers(repoRoot, revRange, TrailerKey)
	if err != nil {
		return nil, err
	}
	for _, tr := range trailers {
		add(Pointer{
			Ref:       tr.Ref,
			Revision:  tr.Revision,
			Source:    PointerModeTrailer,
			CommitSHA: tr.CommitSHA,
		})
	}

	// 2. Scan .agsync/refs/*.json (only when not restricted to an explicit commit range)
	if revRange == "" {
		refsDir := filepath.Join(repoRoot, RefsSubdir)
		if entries, err := os.ReadDir(refsDir); err == nil {
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				data, err := os.ReadFile(filepath.Join(refsDir, e.Name()))
				if err != nil {
					continue
				}
				var fp FilePointer
				if err := json.Unmarshal(data, &fp); err != nil || fp.Ref == "" {
					continue
				}
				add(Pointer{
					Ref:      fp.Ref,
					Revision: fp.Revision,
					Source:   PointerModeFile,
				})
			}
		}
	}

	out := make([]Pointer, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out, nil
}

// DeduplicateLatestByRef keeps only the first (newest) pointer encountered for each session ref.
func DeduplicateLatestByRef(pointers []Pointer) []Pointer {
	seen := make(map[string]struct{}, len(pointers))
	out := make([]Pointer, 0, len(pointers))
	for _, p := range pointers {
		if _, ok := seen[p.Ref]; ok {
			continue
		}
		seen[p.Ref] = struct{}{}
		out = append(out, p)
	}
	return out
}

// InjectCommitTrailers appends Agsync-Session trailers to a git commit message file
// cleanly before any commented lines (starting with '#').
func InjectCommitTrailers(commitMsgPath string, refs []PendingRef) error {
	if len(refs) == 0 {
		return nil
	}
	raw, err := os.ReadFile(commitMsgPath)
	if err != nil {
		return err
	}
	text := string(raw)
	lines := strings.Split(text, "\n")

	// Find where git's trailing comment block begins.
	splitIdx := len(lines)
	for i, l := range lines {
		if strings.HasPrefix(l, "#") {
			splitIdx = i
			break
		}
	}

	msgLines := lines[:splitIdx]
	commentLines := lines[splitIdx:]

	// Trim trailing blank lines from message body.
	for len(msgLines) > 0 && strings.TrimSpace(msgLines[len(msgLines)-1]) == "" {
		msgLines = msgLines[:len(msgLines)-1]
	}

	var toAdd []string
	for _, r := range refs {
		trailer := fmt.Sprintf("%s: %s@%s", TrailerKey, r.Ref, r.RevisionID)
		if !strings.Contains(text, trailer) {
			toAdd = append(toAdd, trailer)
		}
	}
	if len(toAdd) == 0 {
		return nil
	}

	// Add a blank line before trailers unless the commit message already ends with
	// a trailer paragraph (separated from the subject line by a blank line).
	needBlank := len(msgLines) > 0 && !endsWithTrailerParagraph(msgLines)
	if needBlank {
		msgLines = append(msgLines, "")
	}
	msgLines = append(msgLines, toAdd...)

	var finalLines []string
	finalLines = append(finalLines, msgLines...)
	if len(commentLines) > 0 {
		finalLines = append(finalLines, "")
		finalLines = append(finalLines, commentLines...)
	} else {
		finalLines = append(finalLines, "")
	}

	return os.WriteFile(commitMsgPath, []byte(strings.Join(finalLines, "\n")), 0o644)
}

func endsWithTrailerParagraph(lines []string) bool {
	if len(lines) < 3 {
		// Subject-only commit (e.g. "feat: add feature") is never a trailer block.
		return false
	}
	// Walk backward from the end until a blank line.
	i := len(lines) - 1
	foundBlank := false
	for ; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			foundBlank = true
			break
		}
		if !looksLikeTrailer(lines[i]) {
			return false
		}
	}
	return foundBlank
}

func looksLikeTrailer(line string) bool {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 || colon >= len(line)-1 {
		return false
	}
	key := line[:colon]
	for _, r := range key {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return line[colon+1] == ' '
}
