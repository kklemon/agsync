package server

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agsync/agsync/internal/api"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrInvalidInput = errors.New("invalid input")

	validIDRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	validSHA256Re = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Store wraps the SQLite database used by agsync-server.
type Store struct {
	db *sql.DB
}

// RevisionMeta holds storage metadata for a specific session revision.
type RevisionMeta struct {
	SessionRef    string
	RevisionID    string
	ContentSHA256 string
	SizeBytes     int64
	BlobUploaded  bool
}

// OpenStore opens (and initializes if needed) the SQLite database at dbPath.
func OpenStore(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	ref TEXT PRIMARY KEY,
	repo_fingerprint TEXT NOT NULL,
	agent TEXT NOT NULL,
	native_session_id TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	encrypted INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_repo ON sessions(repo_fingerprint);

CREATE TABLE IF NOT EXISTS revisions (
	id TEXT PRIMARY KEY,
	session_ref TEXT NOT NULL REFERENCES sessions(ref) ON DELETE CASCADE,
	parent_rev_id TEXT NOT NULL DEFAULT '',
	commit_sha TEXT NOT NULL DEFAULT '',
	content_sha256 TEXT NOT NULL,
	size_bytes INTEGER NOT NULL,
	blob_uploaded INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_revisions_session_created ON revisions(session_ref, created_at DESC);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	if err := s.migrateLegacySchema(); err != nil {
		return fmt.Errorf("migrate legacy schema: %w", err)
	}
	return nil
}

// migrateLegacySchema upgrades databases created by the earlier multi-user schema
// (where sessions.owner_user_id was NOT NULL) in place without data loss.
func (s *Store) migrateLegacySchema() error {
	rows, err := s.db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	hasOwnerCol := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err == nil && name == "owner_user_id" {
			hasOwnerCol = true
		}
	}
	rows.Close()
	if !hasOwnerCol {
		return nil
	}

	if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() { _, _ = s.db.Exec(`PRAGMA foreign_keys = ON`) }()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	const rebuild = `
CREATE TABLE sessions_v2 (
	ref TEXT PRIMARY KEY,
	repo_fingerprint TEXT NOT NULL,
	agent TEXT NOT NULL,
	native_session_id TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	encrypted INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO sessions_v2 (ref, repo_fingerprint, agent, native_session_id, title, encrypted, created_at, updated_at)
	SELECT ref, repo_fingerprint, agent, native_session_id, title, encrypted, created_at, updated_at FROM sessions;
DROP TABLE IF EXISTS session_grants;
DROP TABLE IF EXISTS api_keys;
DROP TABLE sessions;
DROP TABLE IF EXISTS users;
ALTER TABLE sessions_v2 RENAME TO sessions;
CREATE INDEX IF NOT EXISTS idx_sessions_repo ON sessions(repo_fingerprint);
`
	if _, err := tx.Exec(rebuild); err != nil {
		return err
	}
	return tx.Commit()
}

// RegisterRevision creates or updates a session record and inserts the requested revision.
func (s *Store) RegisterRevision(ref, revID string, req api.PushRevisionRequest, blobAlreadyExists bool) error {
	if !validIDRe.MatchString(ref) || !validIDRe.MatchString(revID) {
		return fmt.Errorf("%w: invalid session ref or revision id", ErrInvalidInput)
	}
	if !validSHA256Re.MatchString(req.ContentSHA256) {
		return fmt.Errorf("%w: content_sha256 must be 64 lowercase hex chars", ErrInvalidInput)
	}
	if req.Agent == "" || req.NativeSessionID == "" || req.SizeBytes <= 0 {
		return fmt.Errorf("%w: agent, native_session_id, and positive size_bytes are required", ErrInvalidInput)
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	encInt := 0
	if req.Encrypted {
		encInt = 1
	}
	uploadedInt := 0
	if blobAlreadyExists {
		uploadedInt = 1
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`
		INSERT INTO sessions (ref, repo_fingerprint, agent, native_session_id, title, encrypted, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ref) DO UPDATE SET
			title = CASE WHEN excluded.title != '' THEN excluded.title ELSE sessions.title END,
			encrypted = excluded.encrypted,
			updated_at = excluded.updated_at`,
		ref, req.RepoFingerprint, req.Agent, req.NativeSessionID, req.Title, encInt, now, now,
	)
	if err != nil {
		return err
	}

	_, err = tx.Exec(`
		INSERT INTO revisions (id, session_ref, parent_rev_id, commit_sha, content_sha256, size_bytes, blob_uploaded, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			commit_sha = CASE WHEN excluded.commit_sha != '' THEN excluded.commit_sha ELSE revisions.commit_sha END,
			blob_uploaded = MAX(revisions.blob_uploaded, excluded.blob_uploaded)`,
		revID, ref, req.ParentRevID, req.CommitSHA, req.ContentSHA256, req.SizeBytes, uploadedInt, now,
	)
	if err != nil {
		return err
	}

	return tx.Commit()
}

// GetRevisionForUpload returns metadata for uploading a revision blob.
func (s *Store) GetRevisionForUpload(ref, revID string) (*RevisionMeta, error) {
	var m RevisionMeta
	var uploaded int
	err := s.db.QueryRow(`
		SELECT session_ref, id, content_sha256, size_bytes, blob_uploaded
		FROM revisions
		WHERE session_ref = ? AND id = ?`, ref, revID,
	).Scan(&m.SessionRef, &m.RevisionID, &m.ContentSHA256, &m.SizeBytes, &uploaded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.BlobUploaded = uploaded != 0
	return &m, nil
}

// MarkBlobUploaded marks a revision's blob available for download.
func (s *Store) MarkBlobUploaded(ref, revID string) error {
	_, err := s.db.Exec(`UPDATE revisions SET blob_uploaded = 1 WHERE session_ref = ? AND id = ?`, ref, revID)
	return err
}

// GetRevisionForDownload returns metadata for downloading an uploaded revision blob.
// If revID is "" or "latest", the most recent uploaded revision is returned.
func (s *Store) GetRevisionForDownload(ref, revID string) (*RevisionMeta, error) {
	var row *sql.Row
	if revID == "" || revID == "latest" {
		row = s.db.QueryRow(`
			SELECT session_ref, id, content_sha256, size_bytes, blob_uploaded
			FROM revisions
			WHERE session_ref = ? AND blob_uploaded = 1
			ORDER BY created_at DESC LIMIT 1`, ref,
		)
	} else {
		row = s.db.QueryRow(`
			SELECT session_ref, id, content_sha256, size_bytes, blob_uploaded
			FROM revisions
			WHERE session_ref = ? AND id = ? AND blob_uploaded = 1`, ref, revID,
		)
	}
	var m RevisionMeta
	var uploaded int
	err := row.Scan(&m.SessionRef, &m.RevisionID, &m.ContentSHA256, &m.SizeBytes, &uploaded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.BlobUploaded = uploaded != 0
	return &m, nil
}

// ResolveSessions returns all requested sessions that exist with uploaded blobs.
func (s *Store) ResolveSessions(queries []api.ResolveRefQuery) ([]api.ResolvedSession, error) {
	results := make([]api.ResolvedSession, 0, len(queries))
	seen := make(map[string]struct{}, len(queries))

	for _, q := range queries {
		if q.Ref == "" {
			continue
		}
		key := q.Ref + "@" + q.Revision
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		rs, err := s.loadResolvedSession(q.Ref, q.Revision)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		results = append(results, *rs)
	}
	return results, nil
}

func (s *Store) loadResolvedSession(ref, revID string) (*api.ResolvedSession, error) {
	var query string
	var args []any
	if revID == "" || revID == "latest" {
		query = `
			SELECT s.ref, r.id, r.parent_rev_id, s.agent, s.native_session_id, s.title,
			       s.repo_fingerprint, r.commit_sha, r.content_sha256, r.size_bytes,
			       s.encrypted, r.created_at, s.updated_at
			FROM sessions s
			JOIN revisions r ON r.session_ref = s.ref
			WHERE s.ref = ? AND r.blob_uploaded = 1
			ORDER BY r.created_at DESC
			LIMIT 1`
		args = []any{ref}
	} else {
		query = `
			SELECT s.ref, r.id, r.parent_rev_id, s.agent, s.native_session_id, s.title,
			       s.repo_fingerprint, r.commit_sha, r.content_sha256, r.size_bytes,
			       s.encrypted, r.created_at, s.updated_at
			FROM sessions s
			JOIN revisions r ON r.session_ref = s.ref
			WHERE s.ref = ? AND r.id = ? AND r.blob_uploaded = 1`
		args = []any{ref, revID}
	}

	var rs api.ResolvedSession
	var enc int
	var createdStr, updatedStr string
	err := s.db.QueryRow(query, args...).Scan(
		&rs.Ref, &rs.RevisionID, &rs.ParentRevID, &rs.Agent, &rs.NativeSessionID, &rs.Title,
		&rs.RepoFingerprint, &rs.CommitSHA, &rs.ContentSHA256, &rs.SizeBytes,
		&enc, &createdStr, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rs.Encrypted = enc != 0
	rs.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	rs.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	return &rs, nil
}

// ListSessions lists the latest uploaded revision of stored sessions, optionally filtered by repo and agent.
func (s *Store) ListSessions(repoFingerprint, agent string) ([]api.ResolvedSession, error) {
	query := `SELECT ref FROM sessions WHERE 1=1`
	var args []any
	if repoFingerprint != "" {
		query += ` AND repo_fingerprint = ?`
		args = append(args, repoFingerprint)
	}
	if agent != "" {
		query += ` AND agent = ?`
		args = append(args, agent)
	}
	query += ` ORDER BY updated_at DESC LIMIT 200`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var refs []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]api.ResolvedSession, 0, len(refs))
	for _, ref := range refs {
		rs, err := s.loadResolvedSession(ref, "latest")
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *rs)
	}
	return out, nil
}
