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

func setupTestServer(t *testing.T) (*Store, *httptest.Server) {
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
	srv := New(store, blobs, Config{MaxUploadBytes: 1024 * 1024})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return store, ts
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

func TestAuthAndPrivateSessionIsolation(t *testing.T) {
	store, ts := setupTestServer(t)

	if _, err := store.CreateUser("alice"); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if _, err := store.CreateUser("bob"); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	aliceKeyInfo, aliceKey, err := store.CreateAPIKey("alice", "laptop")
	if err != nil {
		t.Fatalf("CreateAPIKey alice: %v", err)
	}
	_, bobKey, err := store.CreateAPIKey("bob", "desktop")
	if err != nil {
		t.Fatalf("CreateAPIKey bob: %v", err)
	}

	// Unauthenticated request rejected
	resp := doReq(t, "GET", ts.URL+"/v1/whoami", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Alice authenticates
	resp = doReq(t, "GET", ts.URL+"/v1/whoami", aliceKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 whoami, got %d", resp.StatusCode)
	}
	var who api.WhoAmIResponse
	_ = json.NewDecoder(resp.Body).Decode(&who)
	resp.Body.Close()
	if who.Username != "alice" || who.KeyID != aliceKeyInfo.ID {
		t.Fatalf("unexpected whoami: %+v", who)
	}

	// Alice pushes a session revision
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
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/ags_001/revisions/rev_001", aliceKey, bytes.NewReader(reqBytes))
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
	resp = doReq(t, "PUT", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", aliceKey, bytes.NewReader(payload))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("blob upload failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Pushing identical blob under new revision deduplicates upload
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/ags_001/revisions/rev_002", aliceKey, bytes.NewReader(reqBytes))
	var pushResp2 api.PushRevisionResponse
	_ = json.NewDecoder(resp.Body).Decode(&pushResp2)
	resp.Body.Close()
	if pushResp2.UploadRequired {
		t.Fatalf("expected upload_required=false for deduplicated blob")
	}

	// Bob tries to resolve Alice's private session -> gets empty list (no existence leak!)
	resolveBytes, _ := json.Marshal(api.ResolveRequest{Refs: []api.ResolveRefQuery{{Ref: "ags_001"}}})
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/resolve", bobKey, bytes.NewReader(resolveBytes))
	var bobResolve api.ResolveResponse
	_ = json.NewDecoder(resp.Body).Decode(&bobResolve)
	resp.Body.Close()
	if len(bobResolve.Sessions) != 0 {
		t.Fatalf("bob should not see alice's private session, got %+v", bobResolve.Sessions)
	}

	// Bob tries to download blob directly -> 404
	resp = doReq(t, "GET", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", bobKey, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unauthorized blob download, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Alice grants Bob access
	grantBytes, _ := json.Marshal(api.GrantRequest{Username: "bob"})
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/ags_001/grants", aliceKey, bytes.NewReader(grantBytes))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grant failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Now Bob can resolve & download
	resp = doReq(t, "POST", ts.URL+"/v1/sessions/resolve", bobKey, bytes.NewReader(resolveBytes))
	_ = json.NewDecoder(resp.Body).Decode(&bobResolve)
	resp.Body.Close()
	if len(bobResolve.Sessions) != 1 || bobResolve.Sessions[0].Ref != "ags_001" {
		t.Fatalf("bob should resolve shared session, got %+v", bobResolve.Sessions)
	}

	resp = doReq(t, "GET", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", bobKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob download failed: %d", resp.StatusCode)
	}
	gotBlob, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(gotBlob, payload) {
		t.Fatalf("downloaded blob mismatch")
	}

	// Alice revokes Bob's grant -> Bob loses access again
	resp = doReq(t, "DELETE", ts.URL+"/v1/sessions/ags_001/grants/bob", aliceKey, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke grant failed: %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, "GET", ts.URL+"/v1/sessions/ags_001/revisions/rev_001/blob", bobKey, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after grant revocation, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Revoking Alice's API key locks out future calls
	if err := store.RevokeAPIKey(aliceKeyInfo.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	resp = doReq(t, "GET", ts.URL+"/v1/whoami", aliceKey, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked key, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}
