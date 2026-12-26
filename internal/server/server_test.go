package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/agsync/agsync/internal/api"
)

const testAPIKey = "test-fixed-api-key-123456"

func setupTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "agsync.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	blobs, err := NewBlobStore(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatalf("NewBlobStore: %v", err)
	}
	srv, err := New(store, blobs, Config{
		APIKey:         testAPIKey,
		Version:        "0.1.0-test",
		MaxUploadBytes: 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts
}

func doReq(t *testing.T, method, url, token string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, url, err)
	}
	return resp
}

func TestServerRequiresAPIKeyConfig(t *testing.T) {
	dir := t.TempDir()
	store, _ := OpenStore(filepath.Join(dir, "agsync.db"))
	defer store.Close()
	blobs, _ := NewBlobStore(filepath.Join(dir, "blobs"))

	if _, err := New(store, blobs, Config{}); err == nil {
		t.Fatalf("expected error when APIKey is empty")
	}
}

func TestAuthPushResolveAndDownload(t *testing.T) {
	ts := setupTestServer(t)

	// Missing API key -> 401
	resp := doReq(t, "GET", ts.URL+"/v1/whoami", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Wrong API key -> 401
	resp = doReq(t, "GET", ts.URL+"/v1/whoami", "wrong-key", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong key, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Valid API key -> 200 whoami
	resp = doReq(t, "GET", ts.URL+"/v1/whoami", testAPIKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 whoami, got %d", resp.StatusCode)
	}
	var who api.WhoAmIResponse
	_ = json.NewDecoder(resp.Body).Decode(&who)
	resp.Body.Close()
	if !who.Authenticated || who.Version != "0.1.0-test" {
		t.Fatalf("unexpected whoami: %+v", who)
	}

	// Push a session revision
	payload := []byte("fake-gzip-session-archive-bytes")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])

	pushReq := api.PushRevisionRequest{
		RepoFingerprint: "repo1234",
		Agent:           "claude",
		NativeSessionID: "sess-abc",
		Title:           "Private refactor",
		CommitSHA:       "deadbeef",
		ContentSHA256:   digest,
		SizeBytes:       int64(len(payload)),
		Encrypted:       false,
	}
	reqBytes, _ := json.Marshal(pushReq)
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/ags_001/revisions/rev_001", testAPIKey, bytes.NewReader(reqBytes))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register revision failed: %d", resp.StatusCode)
	}
	var pushResp api.PushRevisionResponse
	_ = json.NewDecoder(resp.Body).Decode(&pushResp)
	resp.Body.Close()
	if !pushResp.UploadRequired {
		t.Fatalf("expected upload_required=true on first push")
	}

	// Upload blob
	resp = doReq(t, "PUT", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", testAPIKey, bytes.NewReader(payload))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("blob upload failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Identical blob under new revision deduplicates upload
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/ags_001/revisions/rev_002", testAPIKey, bytes.NewReader(reqBytes))
	var pushResp2 api.PushRevisionResponse
	_ = json.NewDecoder(resp.Body).Decode(&pushResp2)
	resp.Body.Close()
	if pushResp2.UploadRequired {
		t.Fatalf("expected upload_required=false for deduplicated blob")
	}

	// Resolve with wrong key rejected -> 401
	resolveBytes, _ := json.Marshal(api.ResolveRequest{Refs: []api.ResolveRefQuery{{Ref: "ags_001"}}})
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/resolve", "wrong-key", bytes.NewReader(resolveBytes))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthorized resolve, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Resolve with valid key succeeds
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/resolve", testAPIKey, bytes.NewReader(resolveBytes))
	var resolved api.ResolveResponse
	_ = json.NewDecoder(resp.Body).Decode(&resolved)
	resp.Body.Close()
	if len(resolved.Sessions) != 1 || resolved.Sessions[0].Ref != "ags_001" {
		t.Fatalf("expected resolved session ags_001, got %+v", resolved.Sessions)
	}

	// Download blob succeeds and matches bytes
	resp = doReq(t, "GET", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", testAPIKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download failed: %d", resp.StatusCode)
	}
	gotBlob, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(gotBlob, payload) {
		t.Fatalf("downloaded blob mismatch")
	}

	// Missing ref returns 404
	resp = doReq(t, "GET", ts.URL+"/v1/sessions/ags_missing/revisions/latest/blob", testAPIKey, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing session, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}
