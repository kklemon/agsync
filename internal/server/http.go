package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/agsync/agsync/internal/api"
)

// Config configures the HTTP server behavior.
type Config struct {
	APIKey         string
	Version        string
	MaxUploadBytes int64
}

// Server serves the agsync HTTP API.
type Server struct {
	store      *Store
	blobs      *BlobStore
	cfg        Config
	apiKeyHash [32]byte
	mux        *http.ServeMux
}

// New constructs an HTTP handler backed by store and blobs using a fixed API key.
func New(store *Store, blobs *BlobStore, cfg Config) (*Server, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("API key is required (set AGSYNC_API_KEY or pass --api-key)")
	}
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = 100 * 1024 * 1024 // 100 MiB default
	}
	s := &Server{
		store:      store,
		blobs:      blobs,
		cfg:        cfg,
		apiKeyHash: sha256.Sum256([]byte(apiKey)),
		mux:        http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.Handle("GET /v1/whoami", s.requireAuth(s.handleWhoAmI))
	s.mux.Handle("POST /v1/sessions/{ref}/revisions/{rev}", s.requireAuth(s.handleRegisterRevision))
	s.mux.Handle("PUT /v1/sessions/{ref}/revisions/{rev}/blob", s.requireAuth(s.handleUploadBlob))
	s.mux.Handle("POST /v1/sessions/resolve", s.requireAuth(s.handleResolve))
	s.mux.Handle("GET /v1/sessions", s.requireAuth(s.handleListSessions))
	s.mux.Handle("GET /v1/sessions/{ref}/revisions/{rev}/blob", s.requireAuth(s.handleDownloadBlob))
}

func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		token := ""
		if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			token = strings.TrimSpace(authHdr[7:])
		}
		if token == "" {
			writeError(w, http.StatusUnauthorized, "missing bearer API key")
			return
		}
		gotHash := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(gotHash[:], s.apiKeyHash[:]) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid API key")
			return
		}
		next(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, api.ErrorResponse{Error: msg})
}

func writeInternalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	log.Printf("ERROR %s %s: %s: %v", r.Method, r.URL.Path, msg, err)
	writeError(w, http.StatusInternalServerError, msg)
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024))
	return dec.Decode(dst)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.WhoAmIResponse{
		Authenticated: true,
		Version:       s.cfg.Version,
	})
}

func (s *Server) handleRegisterRevision(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	rev := r.PathValue("rev")

	var req api.PushRevisionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if req.SizeBytes > s.cfg.MaxUploadBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("bundle size exceeds limit of %d bytes", s.cfg.MaxUploadBytes))
		return
	}

	hasBlob := s.blobs.Has(req.ContentSHA256)
	if err := s.store.RegisterRevision(ref, rev, req, hasBlob); err != nil {
		if errors.Is(err, ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeInternalError(w, r, "failed to register revision", err)
		return
	}

	writeJSON(w, http.StatusOK, api.PushRevisionResponse{
		Ref:            ref,
		RevisionID:     rev,
		UploadRequired: !hasBlob,
	})
}

func (s *Server) handleUploadBlob(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	rev := r.PathValue("rev")

	meta, err := s.store.GetRevisionForUpload(ref, rev)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "session revision not found")
			return
		}
		writeInternalError(w, r, "failed to look up revision", err)
		return
	}

	n, err := s.blobs.Put(meta.ContentSHA256, r.Body, s.cfg.MaxUploadBytes)
	if err != nil {
		switch {
		case errors.Is(err, ErrBlobTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, ErrHashMismatch):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeInternalError(w, r, "failed to store blob", err)
		}
		return
	}
	if n != meta.SizeBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("uploaded %d bytes, expected %d", n, meta.SizeBytes))
		return
	}

	if err := s.store.MarkBlobUploaded(ref, rev); err != nil {
		writeInternalError(w, r, "failed to finalize revision", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ref":         ref,
		"revision_id": rev,
		"size_bytes":  n,
		"status":      "uploaded",
	})
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	var req api.ResolveRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if len(req.Refs) > 500 {
		writeError(w, http.StatusBadRequest, "too many refs in a single resolve request (max 500)")
		return
	}
	sessions, err := s.store.ResolveSessions(req.Refs)
	if err != nil {
		writeInternalError(w, r, "failed to resolve sessions", err)
		return
	}
	writeJSON(w, http.StatusOK, api.ResolveResponse{Sessions: sessions})
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	agent := strings.TrimSpace(r.URL.Query().Get("agent"))

	sessions, err := s.store.ListSessions(repo, agent)
	if err != nil {
		writeInternalError(w, r, "failed to list sessions", err)
		return
	}
	writeJSON(w, http.StatusOK, api.ListSessionsResponse{Sessions: sessions})
}

func (s *Server) handleDownloadBlob(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	rev := r.PathValue("rev")

	meta, err := s.store.GetRevisionForDownload(ref, rev)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "session revision not found")
			return
		}
		writeInternalError(w, r, "failed to load revision", err)
		return
	}

	f, err := s.blobs.Open(meta.ContentSHA256)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "blob missing")
			return
		}
		writeInternalError(w, r, "failed to open blob", err)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Agsync-SHA256", meta.ContentSHA256)
	w.Header().Set("X-Agsync-Revision", meta.RevisionID)
	w.Header().Set("Content-Length", strconv.FormatInt(meta.SizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}
