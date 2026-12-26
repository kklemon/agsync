package api

import "time"

// WhoAmIResponse is returned by GET /v1/whoami to verify connectivity and API key auth.
type WhoAmIResponse struct {
	Authenticated bool   `json:"authenticated"`
	Version       string `json:"version,omitempty"`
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

// ResolvedSession describes a stored session revision.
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
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ResolveResponse returns resolved sessions found on the server.
type ResolveResponse struct {
	Sessions []ResolvedSession `json:"sessions"`
}

// ListSessionsResponse is returned by GET /v1/sessions.
type ListSessionsResponse struct {
	Sessions []ResolvedSession `json:"sessions"`
}

// ErrorResponse is the JSON error envelope returned by the API.
type ErrorResponse struct {
	Error string `json:"error"`
}
