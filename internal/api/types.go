package api

import "time"

// WhoAmIResponse is returned by GET /v1/whoami.
type WhoAmIResponse struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	KeyID    string `json:"key_id"`
	KeyLabel string `json:"key_label,omitempty"`
}

// PushRevisionRequest registers a new revision for a session ref.
type PushRevisionRequest struct {
	RepoFingerprint string `json:"repo_fingerprint"`
	Agent           string `json:"agent"`
	NativeSessionID string `json:"native_session_id"`
	Title           string `json:"title,omitempty"`
	ParentRevID     string `json:"parent_rev_id,omitempty"`
	CommitSHA       string `json:"commit_sha,omitempty"`
	ContentSHA256   string `json:"content_sha256"`
	SizeBytes       int64  `json:"size_bytes"`
	Encrypted       bool   `json:"encrypted"`
	Visibility      string `json:"visibility,omitempty"` // "private" (default) or "shared"
}

// PushRevisionResponse tells the client whether the binary blob needs uploading.
type PushRevisionResponse struct {
	Ref            string `json:"ref"`
	RevisionID     string `json:"revision_id"`
	UploadRequired bool   `json:"upload_required"`
}

// ResolveRefQuery identifies a session ref and optional specific revision.
type ResolveRefQuery struct {
	Ref      string `json:"ref"`
	Revision string `json:"revision,omitempty"`
}

// ResolveRequest resolves a batch of pointer references discovered in a git repo.
type ResolveRequest struct {
	Refs []ResolveRefQuery `json:"refs"`
}

// ResolvedSession describes a session revision accessible to the caller.
type ResolvedSession struct {
	Ref             string    `json:"ref"`
	RevisionID      string    `json:"revision_id"`
	ParentRevID     string    `json:"parent_rev_id,omitempty"`
	Agent           string    `json:"agent"`
	NativeSessionID string    `json:"native_session_id"`
	Title           string    `json:"title,omitempty"`
	RepoFingerprint string    `json:"repo_fingerprint"`
	CommitSHA       string    `json:"commit_sha,omitempty"`
	ContentSHA256   string    `json:"content_sha256"`
	SizeBytes       int64     `json:"size_bytes"`
	Encrypted       bool      `json:"encrypted"`
	Visibility      string    `json:"visibility"`
	OwnerUsername   string    `json:"owner_username"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ResolveResponse returns only the sessions the authenticated user is authorized to access.
type ResolveResponse struct {
	Sessions []ResolvedSession `json:"sessions"`
}

// ListSessionsResponse is returned by GET /v1/sessions.
type ListSessionsResponse struct {
	Sessions []ResolvedSession `json:"sessions"`
}

// GrantRequest adds a user to a session's access list.
type GrantRequest struct {
	Username string `json:"username"`
}

// GrantsResponse reports the current visibility and granted usernames for a session.
type GrantsResponse struct {
	Ref        string   `json:"ref"`
	Visibility string   `json:"visibility"`
	Grants     []string `json:"grants"`
}

// ErrorResponse is the JSON error envelope returned by the API.
type ErrorResponse struct {
	Error string `json:"error"`
}
