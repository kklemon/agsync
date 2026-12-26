package server

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/agsync/agsync/internal/api"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrForbidden    = errors.New("forbidden")
	ErrUnauthorized = errors.New("unauthorized")
	ErrConflict     = errors.New("conflict")
	ErrInvalidInput = errors.New("invalid input")

	validUsernameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	validIDRe       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	validSHA256Re   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// Store wraps the SQLite database used by agsync-server.
type Store struct {
	db *sql.DB
}

// User represents a registered server user.
type User struct {
	ID        string
	Username  string
	CreatedAt time.Time
}

// APIKeyInfo describes an API key (without its secret plaintext).
type APIKeyInfo struct {
	ID         string
	UserID     string
	Username   string
	Prefix     string
	Label      string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

// AuthIdentity represents the authenticated caller of an API request.
type AuthIdentity struct {
	UserID   string
	Username string
	KeyID    string
	KeyLabel string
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
	// SQLite handles concurrent readers cleanly in WAL mode, while capping open conns
	// to 1 in-process eliminates SQLITE_BUSY write contention.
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
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	username TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	prefix TEXT NOT NULL,
	key_hash TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_api_keys_user_id ON api_keys(user_id);

CREATE TABLE IF NOT EXISTS sessions (
	ref TEXT PRIMARY KEY,
	owner_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	repo_fingerprint TEXT NOT NULL,
	agent TEXT NOT NULL,
	native_session_id TEXT NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	visibility TEXT NOT NULL DEFAULT 'private',
	encrypted INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_owner ON sessions(owner_user_id);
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

CREATE TABLE IF NOT EXISTS session_grants (
	session_ref TEXT NOT NULL REFERENCES sessions(ref) ON DELETE CASCADE,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	granted_at TEXT NOT NULL,
	PRIMARY KEY (session_ref, user_id)
);
CREATE INDEX IF NOT EXISTS idx_session_grants_user ON session_grants(user_id);
`
	_, err := s.db.Exec(schema)
	if err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashAPIKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// CreateUser registers a new user account.
func (s *Store) CreateUser(username string) (*User, error) {
	username = strings.TrimSpace(username)
	if !validUsernameRe.MatchString(username) {
		return nil, fmt.Errorf("%w: username must match %s", ErrInvalidInput, validUsernameRe.String())
	}
	idHex, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	u := &User{
		ID:        "usr_" + idHex,
		Username:  username,
		CreatedAt: time.Now().UTC(),
	}
	_, err = s.db.Exec(
		`INSERT INTO users (id, username, created_at) VALUES (?, ?, ?)`,
		u.ID, u.Username, u.CreatedAt.Format(time.RFC3339Nano),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("%w: user %q already exists", ErrConflict, username)
		}
		return nil, err
	}
	return u, nil
}

// ListUsers returns all users ordered by username.
func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT id, username, created_at FROM users ORDER BY username ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		var ts string
		if err := rows.Scan(&u.ID, &u.Username, &ts); err != nil {
			return nil, err
		}
		u.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
		users = append(users, u)
	}
	return users, rows.Err()
}

func (s *Store) getUserByUsername(username string) (*User, error) {
	var u User
	var ts string
	err := s.db.QueryRow(
		`SELECT id, username, created_at FROM users WHERE username = ?`,
		username,
	).Scan(&u.ID, &u.Username, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &u, nil
}

// CreateAPIKey generates a new random API key for username and returns the metadata
// plus the raw secret key (which is only returned once and stored hashed).
func (s *Store) CreateAPIKey(username, label string) (*APIKeyInfo, string, error) {
	u, err := s.getUserByUsername(username)
	if err != nil {
		return nil, "", fmt.Errorf("lookup user %q: %w", username, err)
	}
	keyIDHex, err := randomHex(8)
	if err != nil {
		return nil, "", err
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return nil, "", err
	}
	rawKey := "ags_live_" + base64.RawURLEncoding.EncodeToString(secretBytes)
	prefix := rawKey[:16]
	keyHash := hashAPIKey(rawKey)
	now := time.Now().UTC()

	info := &APIKeyInfo{
		ID:        "key_" + keyIDHex,
		UserID:    u.ID,
		Username:  u.Username,
		Prefix:    prefix,
		Label:     strings.TrimSpace(label),
		CreatedAt: now,
	}
	_, err = s.db.Exec(
		`INSERT INTO api_keys (id, user_id, prefix, key_hash, label, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		info.ID, info.UserID, info.Prefix, keyHash, info.Label, now.Format(time.RFC3339Nano),
	)
	if err != nil {
		return nil, "", err
	}
	return info, rawKey, nil
}

// ListAPIKeys lists API keys, optionally filtered by username.
func (s *Store) ListAPIKeys(username string) ([]APIKeyInfo, error) {
	query := `
		SELECT k.id, k.user_id, u.username, k.prefix, k.label, k.created_at, k.last_used_at, k.revoked_at
		FROM api_keys k
		JOIN users u ON u.id = k.user_id`
	var args []any
	if username != "" {
		query += ` WHERE u.username = ?`
		args = append(args, username)
	}
	query += ` ORDER BY k.created_at DESC`

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []APIKeyInfo
	for rows.Next() {
		var k APIKeyInfo
		var createdStr string
		var lastUsedStr, revokedStr sql.NullString
		if err := rows.Scan(&k.ID, &k.UserID, &k.Username, &k.Prefix, &k.Label, &createdStr, &lastUsedStr, &revokedStr); err != nil {
			return nil, err
		}
		k.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		if lastUsedStr.Valid && lastUsedStr.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, lastUsedStr.String); err == nil {
				k.LastUsedAt = &t
			}
		}
		if revokedStr.Valid && revokedStr.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, revokedStr.String); err == nil {
				k.RevokedAt = &t
			}
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// RevokeAPIKey marks an API key revoked so it can no longer authenticate.
func (s *Store) RevokeAPIKey(keyID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.Exec(`UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, now, keyID)
	if err != nil {
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// AuthenticateAPIKey validates a raw bearer token and returns the caller's identity.
func (s *Store) AuthenticateAPIKey(rawKey string) (*AuthIdentity, error) {
	if rawKey == "" {
		return nil, ErrUnauthorized
	}
	keyHash := hashAPIKey(rawKey)
	var id AuthIdentity
	var revoked sql.NullString
	err := s.db.QueryRow(`
		SELECT k.id, k.label, k.revoked_at, u.id, u.username
		FROM api_keys k
		JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = ?`, keyHash,
	).Scan(&id.KeyID, &id.KeyLabel, &revoked, &id.UserID, &id.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if revoked.Valid && revoked.String != "" {
		return nil, ErrUnauthorized
	}
	_, _ = s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, time.Now().UTC().Format(time.RFC3339Nano), id.KeyID)
	return &id, nil
}

func (s *Store) canAccessSession(sessionRef, userID string) (canRead bool, isOwner bool, exists bool, err error) {
	var ownerID string
	err = s.db.QueryRow(`SELECT owner_user_id FROM sessions WHERE ref = ?`, sessionRef).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, false, nil
	}
	if err != nil {
		return false, false, false, err
	}
	if ownerID == userID {
		return true, true, true, nil
	}
	var granted int
	err = s.db.QueryRow(`SELECT 1 FROM session_grants WHERE session_ref = ? AND user_id = ?`, sessionRef, userID).Scan(&granted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, true, nil
	}
	if err != nil {
		return false, false, true, err
	}
	return true, false, true, nil
}

// RegisterRevision creates or updates a session record and inserts the requested revision.
// blobAlreadyExists indicates whether the content-addressed blob is already on disk.
func (s *Store) RegisterRevision(caller *AuthIdentity, ref, revID string, req api.PushRevisionRequest, blobAlreadyExists bool) error {
	if !validIDRe.MatchString(ref) || !validIDRe.MatchString(revID) {
		return fmt.Errorf("%w: invalid session ref or revision id", ErrInvalidInput)
	}
	if !validSHA256Re.MatchString(req.ContentSHA256) {
		return fmt.Errorf("%w: content_sha256 must be 64 lowercase hex chars", ErrInvalidInput)
	}
	if req.Agent == "" || req.NativeSessionID == "" || req.SizeBytes <= 0 {
		return fmt.Errorf("%w: agent, native_session_id, and positive size_bytes are required", ErrInvalidInput)
	}

	canRead, _, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return err
	}
	if exists && !canRead {
		return ErrForbidden
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	encInt := 0
	if req.Encrypted {
		encInt = 1
	}
	vis := req.Visibility
	if vis == "" {
		vis = "private"
	}
	if vis != "private" && vis != "shared" {
		return fmt.Errorf("%w: visibility must be private or shared", ErrInvalidInput)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if !exists {
		_, err = tx.Exec(`
			INSERT INTO sessions (ref, owner_user_id, repo_fingerprint, agent, native_session_id, title, visibility, encrypted, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ref, caller.UserID, req.RepoFingerprint, req.Agent, req.NativeSessionID, req.Title, vis, encInt, now, now,
		)
		if err != nil {
			return err
		}
	} else {
		_, err = tx.Exec(`
			UPDATE sessions
			SET title = CASE WHEN ? != '' THEN ? ELSE title END,
			    encrypted = ?,
			    updated_at = ?
			WHERE ref = ?`,
			req.Title, req.Title, encInt, now, ref,
		)
		if err != nil {
			return err
		}
	}

	uploadedInt := 0
	if blobAlreadyExists {
		uploadedInt = 1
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

// RevisionMeta returns revision details if the caller is authorized to access the session.
type RevisionMeta struct {
	SessionRef    string
	RevisionID    string
	ContentSHA256 string
	SizeBytes     int64
	BlobUploaded  bool
}

// GetRevisionForUpload returns metadata for uploading a revision blob (owner or granted user only).
func (s *Store) GetRevisionForUpload(caller *AuthIdentity, ref, revID string) (*RevisionMeta, error) {
	canRead, _, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return nil, err
	}
	if !exists || !canRead {
		return nil, ErrNotFound
	}
	var m RevisionMeta
	var uploaded int
	err = s.db.QueryRow(`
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

// GetRevisionForDownload returns metadata for downloading a revision blob.
// If revID == "latest", the most recent uploaded revision is returned.
func (s *Store) GetRevisionForDownload(caller *AuthIdentity, ref, revID string) (*RevisionMeta, error) {
	canRead, _, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return nil, err
	}
	if !exists || !canRead {
		return nil, ErrNotFound
	}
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
	err = row.Scan(&m.SessionRef, &m.RevisionID, &m.ContentSHA256, &m.SizeBytes, &uploaded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.BlobUploaded = uploaded != 0
	return &m, nil
}

// ResolveSessions returns only the requested sessions that the caller is authorized to read.
// Unauthorized or nonexistent refs are silently omitted to avoid existence leaks.
func (s *Store) ResolveSessions(caller *AuthIdentity, queries []api.ResolveRefQuery) ([]api.ResolvedSession, error) {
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

		canRead, _, exists, err := s.canAccessSession(q.Ref, caller.UserID)
		if err != nil {
			return nil, err
		}
		if !exists || !canRead {
			continue
		}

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
			       s.encrypted, s.visibility, u.username, r.created_at, s.updated_at
			FROM sessions s
			JOIN users u ON u.id = s.owner_user_id
			JOIN revisions r ON r.session_ref = s.ref
			WHERE s.ref = ? AND r.blob_uploaded = 1
			ORDER BY r.created_at DESC
			LIMIT 1`
		args = []any{ref}
	} else {
		query = `
			SELECT s.ref, r.id, r.parent_rev_id, s.agent, s.native_session_id, s.title,
			       s.repo_fingerprint, r.commit_sha, r.content_sha256, r.size_bytes,
			       s.encrypted, s.visibility, u.username, r.created_at, s.updated_at
			FROM sessions s
			JOIN users u ON u.id = s.owner_user_id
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
		&enc, &rs.Visibility, &rs.OwnerUsername, &createdStr, &updatedStr,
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

// ListAccessibleSessions lists the latest uploaded revision of every session owned by
// or shared with caller, optionally filtered by repo fingerprint and agent.
func (s *Store) ListAccessibleSessions(caller *AuthIdentity, repoFingerprint, agent string) ([]api.ResolvedSession, error) {
	query := `
		SELECT s.ref
		FROM sessions s
		WHERE (s.owner_user_id = ? OR EXISTS (
			SELECT 1 FROM session_grants g WHERE g.session_ref = s.ref AND g.user_id = ?
		))`
	args := []any{caller.UserID, caller.UserID}
	if repoFingerprint != "" {
		query += ` AND s.repo_fingerprint = ?`
		args = append(args, repoFingerprint)
	}
	if agent != "" {
		query += ` AND s.agent = ?`
		args = append(args, agent)
	}
	query += ` ORDER BY s.updated_at DESC LIMIT 200`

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

// ListGrants returns the visibility and usernames granted access to a session (owner-only).
func (s *Store) ListGrants(caller *AuthIdentity, ref string) (*api.GrantsResponse, error) {
	_, isOwner, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return nil, err
	}
	if !exists || !isOwner {
		return nil, ErrNotFound
	}
	var vis string
	if err := s.db.QueryRow(`SELECT visibility FROM sessions WHERE ref = ?`, ref).Scan(&vis); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`
		SELECT u.username
		FROM session_grants g
		JOIN users u ON u.id = g.user_id
		WHERE g.session_ref = ?
		ORDER BY u.username ASC`, ref,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grants := make([]string, 0)
	for rows.Next() {
		var uname string
		if err := rows.Scan(&uname); err != nil {
			return nil, err
		}
		grants = append(grants, uname)
	}
	return &api.GrantsResponse{
		Ref:        ref,
		Visibility: vis,
		Grants:     grants,
	}, rows.Err()
}

// GrantAccess grants username read/push access to ref (owner-only).
func (s *Store) GrantAccess(caller *AuthIdentity, ref, targetUsername string) (*api.GrantsResponse, error) {
	_, isOwner, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return nil, err
	}
	if !exists || !isOwner {
		return nil, ErrNotFound
	}
	target, err := s.getUserByUsername(targetUsername)
	if err != nil {
		return nil, fmt.Errorf("target user %q: %w", targetUsername, err)
	}
	if target.ID == caller.UserID {
		return s.ListGrants(caller, ref)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = s.db.Exec(
		`INSERT OR IGNORE INTO session_grants (session_ref, user_id, granted_at) VALUES (?, ?, ?)`,
		ref, target.ID, now,
	)
	if err != nil {
		return nil, err
	}
	_, err = s.db.Exec(`UPDATE sessions SET visibility = 'shared', updated_at = ? WHERE ref = ?`, now, ref)
	if err != nil {
		return nil, err
	}
	return s.ListGrants(caller, ref)
}

// RevokeAccess removes username from a session's grants (owner-only).
func (s *Store) RevokeAccess(caller *AuthIdentity, ref, targetUsername string) (*api.GrantsResponse, error) {
	_, isOwner, exists, err := s.canAccessSession(ref, caller.UserID)
	if err != nil {
		return nil, err
	}
	if !exists || !isOwner {
		return nil, ErrNotFound
	}
	target, err := s.getUserByUsername(targetUsername)
	if err != nil {
		return nil, fmt.Errorf("target user %q: %w", targetUsername, err)
	}
	_, err = s.db.Exec(`DELETE FROM session_grants WHERE session_ref = ? AND user_id = ?`, ref, target.ID)
	if err != nil {
		return nil, err
	}
	var remaining int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM session_grants WHERE session_ref = ?`, ref).Scan(&remaining)
	if remaining == 0 {
		_, _ = s.db.Exec(`UPDATE sessions SET visibility = 'private', updated_at = ? WHERE ref = ?`, time.Now().UTC().Format(time.RFC3339Nano), ref)
	}
	return s.ListGrants(caller, ref)
}
