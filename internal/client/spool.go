package client

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agsync/agsync/internal/api"
	"github.com/agsync/agsync/internal/gitutil"
)

// LocalState persists per-repository session mappings and pending hook handoff
// inside .git/agsync/state.json (never committed to Git).
type LocalState struct {
	Sessions    map[string]SessionState `json:"sessions"` // key: "<agent>:<native_id>"
	PendingRefs []PendingRef            `json:"pending_refs,omitempty"`
}

// SessionState tracks the remote identity and last synced snapshot of a local agent session.
type SessionState struct {
	Ref               string    `json:"ref"`
	Agent             string    `json:"agent"`
	NativeID          string    `json:"native_id"`
	LastFingerprint   string    `json:"last_fingerprint,omitempty"`
	LastContentSHA256 string    `json:"last_content_sha256,omitempty"`
	LastRevID         string    `json:"last_rev_id,omitempty"`
	LastSyncedRevID   string    `json:"last_synced_rev_id,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

// PendingRef is staged during pre-commit and consumed by prepare-commit-msg and post-commit.
type PendingRef struct {
	Ref        string `json:"ref"`
	RevisionID string `json:"revision_id"`
	Agent      string `json:"agent"`
	NativeID   string `json:"native_id"`
}

// OutboxItem represents a locally packed session snapshot queued for upload.
type OutboxItem struct {
	Ref        string                  `json:"ref"`
	RevisionID string                  `json:"revision_id"`
	Request    api.PushRevisionRequest `json:"request"`
	CreatedAt  time.Time               `json:"created_at"`
}

// Spool manages local state, outbox queue, and downloaded blob cache under .git/agsync/.
type Spool struct {
	root string
}

// OpenSpool initializes the local .git/agsync storage for repoRoot.
func OpenSpool(repoRoot string) (*Spool, error) {
	gitDir, err := gitutil.GitDir(repoRoot)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(gitDir, "agsync")
	for _, sub := range []string{"", "outbox", "cache"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o700); err != nil {
			return nil, err
		}
	}
	return &Spool{root: root}, nil
}

func (s *Spool) statePath() string {
	return filepath.Join(s.root, "state.json")
}

// LoadState reads .git/agsync/state.json.
func (s *Spool) LoadState() (*LocalState, error) {
	data, err := os.ReadFile(s.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return &LocalState{Sessions: map[string]SessionState{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var st LocalState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, err
	}
	if st.Sessions == nil {
		st.Sessions = map[string]SessionState{}
	}
	return &st, nil
}

// SaveState atomically persists .git/agsync/state.json.
func (s *Spool) SaveState(st *LocalState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := s.statePath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.statePath())
}

// Enqueue writes an outbox item and its binary blob for later upload.
func (s *Spool) Enqueue(item OutboxItem, blob []byte) error {
	blobPath := filepath.Join(s.root, "outbox", item.RevisionID+".blob")
	metaPath := filepath.Join(s.root, "outbox", item.RevisionID+".json")

	if err := os.WriteFile(blobPath, blob, 0o600); err != nil {
		return err
	}
	data, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(metaPath, data, 0o600); err != nil {
		return err
	}
	// Also populate local cache by SHA-256 so `agsync view` works offline immediately.
	_ = s.PutCache(item.Request.ContentSHA256, blob)
	return nil
}

// UpdateOutboxCommitSHA attaches the real commit SHA to queued items after post-commit.
func (s *Spool) UpdateOutboxCommitSHA(revID, commitSHA string) error {
	metaPath := filepath.Join(s.root, "outbox", revID+".json")
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return err
	}
	var item OutboxItem
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	item.Request.CommitSHA = commitSHA
	updated, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(metaPath, updated, 0o600)
}

// ListOutbox returns all queued outbox items ordered oldest-first.
func (s *Spool) ListOutbox() ([]OutboxItem, error) {
	outboxDir := filepath.Join(s.root, "outbox")
	entries, err := os.ReadDir(outboxDir)
	if err != nil {
		return nil, err
	}
	var items []OutboxItem
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(outboxDir, e.Name()))
		if err != nil {
			continue
		}
		var item OutboxItem
		if err := json.Unmarshal(data, &item); err != nil {
			continue
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].CreatedAt.Before(items[j].CreatedAt)
	})
	return items, nil
}

// ReadOutboxBlob loads the packed bytes for a queued revision.
func (s *Spool) ReadOutboxBlob(revID string) ([]byte, error) {
	return os.ReadFile(filepath.Join(s.root, "outbox", revID+".blob"))
}

// RemoveOutbox deletes an uploaded item from the outbox.
func (s *Spool) RemoveOutbox(revID string) {
	_ = os.Remove(filepath.Join(s.root, "outbox", revID+".json"))
	_ = os.Remove(filepath.Join(s.root, "outbox", revID+".blob"))
}

// PutCache stores a bundle blob in .git/agsync/cache/<sha256>.
func (s *Spool) PutCache(sha256Hex string, blob []byte) error {
	if sha256Hex == "" {
		return nil
	}
	return os.WriteFile(filepath.Join(s.root, "cache", sha256Hex), blob, 0o600)
}

// GetCache retrieves a cached bundle blob if present.
func (s *Spool) GetCache(sha256Hex string) ([]byte, bool) {
	if sha256Hex == "" {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(s.root, "cache", sha256Hex))
	if err != nil {
		return nil, false
	}
	return data, true
}

func sessionStateKey(agent, nativeID string) string {
	return agent + ":" + nativeID
}

func newOpaqueID(prefix string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b)), nil
}
