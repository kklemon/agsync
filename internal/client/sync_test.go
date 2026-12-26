package client

import (
	"bytes"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agsync/agsync/internal/adapter"
	"github.com/agsync/agsync/internal/server"
)

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestEndToEndMultiDeviceSyncAndPrivacy(t *testing.T) {
	// 1. Start real agsync-server
	srvDir := t.TempDir()
	store, err := server.OpenStore(filepath.Join(srvDir, "agsync.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()
	blobs, err := server.NewBlobStore(filepath.Join(srvDir, "blobs"))
	if err != nil {
		t.Fatalf("NewBlobStore: %v", err)
	}
	ts := httptest.NewServer(server.New(store, blobs, server.Config{}))
	defer ts.Close()

	_, _ = store.CreateUser("alice")
	_, _ = store.CreateUser("bob")
	_, aliceKey, err := store.CreateAPIKey("alice", "laptop-a")
	if err != nil {
		t.Fatalf("CreateAPIKey alice: %v", err)
	}
	_, bobKey, err := store.CreateAPIKey("bob", "laptop-b")
	if err != nil {
		t.Fatalf("CreateAPIKey bob: %v", err)
	}

	// 2. Create bare git remote + Device A checkout
	bareRepo := filepath.Join(t.TempDir(), "remote.git")
	_ = os.MkdirAll(bareRepo, 0o755)
	runGitCmd(t, bareRepo, "init", "--bare", "-b", "main")

	repoA := filepath.Join(t.TempDir(), "device-a", "myproj")
	_ = os.MkdirAll(repoA, 0o755)
	runGitCmd(t, repoA, "init", "-b", "main")
	runGitCmd(t, repoA, "remote", "add", "origin", bareRepo)
	_ = os.WriteFile(filepath.Join(repoA, "app.go"), []byte("package main\n"), 0o644)
	runGitCmd(t, repoA, "add", "app.go")
	runGitCmd(t, repoA, "commit", "-m", "initial commit")

	// 3. Create synthetic Claude session on Device A referencing app.go
	claudeA := filepath.Join(t.TempDir(), "claude-a")
	canonicalRepoA, _ := filepath.EvalSymlinks(repoA)
	projDirA := filepath.Join(claudeA, "projects", adapter.EncodeClaudeProjectPath(canonicalRepoA))
	_ = os.MkdirAll(projDirA, 0o755)
	sessPathA := filepath.Join(projDirA, "aaaa1111-2222-3333-4444-555555555555.jsonl")
	sessBody := `{"type":"ai-title","aiTitle":"Add feature on Device A","sessionId":"aaaa1111-2222-3333-4444-555555555555"}` + "\n" +
		`{"type":"user","sessionId":"aaaa1111-2222-3333-4444-555555555555","cwd":"` + canonicalRepoA + `","timestamp":"2026-12-26T18:00:00Z","message":{"role":"user","content":"Update app.go with token sk-ant-api03-1234567890abcdefghijklmnop"}}` + "\n" +
		`{"type":"assistant","sessionId":"aaaa1111-2222-3333-4444-555555555555","cwd":"` + canonicalRepoA + `","timestamp":"2026-12-26T18:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":"` + filepath.Join(canonicalRepoA, "app.go") + `"}}]}}` + "\n"
	_ = os.WriteFile(sessPathA, []byte(sessBody), 0o600)

	// 4. Simulate pre-commit -> prepare-commit-msg -> git commit -> post-commit -> pre-push on Device A (with E2EE!)
	_ = os.WriteFile(filepath.Join(repoA, "app.go"), []byte("package main\nfunc main(){}\n"), 0o644)
	runGitCmd(t, repoA, "add", "app.go")

	spoolA, err := OpenSpool(repoA)
	if err != nil {
		t.Fatalf("OpenSpool A: %v", err)
	}
	engA := &Engine{
		RepoRoot: canonicalRepoA,
		Config: &EffectiveConfig{
			ServerURL:     ts.URL,
			APIKey:        aliceKey,
			EncryptionKey: "my-e2ee-secret",
			RedactSecrets: true,
			PointerMode:   PointerModeTrailer,
			LookbackHours: -1,
			Agents:        []string{"claude"},
			Dirs:          adapter.DirOverrides{ClaudeDir: claudeA},
		},
		Registry: adapter.DefaultRegistry(adapter.DirOverrides{ClaudeDir: claudeA}),
		Spool:    spoolA,
		Out:      &bytes.Buffer{},
		Err:      &bytes.Buffer{},
	}

	if err := engA.RunPreCommit(); err != nil {
		t.Fatalf("RunPreCommit: %v", err)
	}
	msgFile := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
	_ = os.WriteFile(msgFile, []byte("feat: implement main\n\n# Please enter the commit message\n"), 0o644)
	if err := engA.RunPrepareCommitMsg(msgFile, ""); err != nil {
		t.Fatalf("RunPrepareCommitMsg: %v", err)
	}
	msgBytes, _ := os.ReadFile(msgFile)
	if !strings.Contains(string(msgBytes), "Agsync-Session: ags_") {
		t.Fatalf("expected Agsync-Session trailer injected, got:\n%s", string(msgBytes))
	}
	runGitCmd(t, repoA, "commit", "--cleanup=strip", "-F", msgFile)
	if err := engA.RunPostCommit(); err != nil {
		t.Fatalf("RunPostCommit: %v", err)
	}
	if err := engA.RunPrePush(nil); err != nil {
		t.Fatalf("RunPrePush: %v", err)
	}
	runGitCmd(t, repoA, "push", "-u", "origin", "main")

	// 5. Clone repo onto Device B at a different directory path
	repoB := filepath.Join(t.TempDir(), "device-b", "cloned-proj")
	_ = os.MkdirAll(filepath.Dir(repoB), 0o755)
	runGitCmd(t, filepath.Dir(repoB), "clone", bareRepo, repoB)
	canonicalRepoB, _ := filepath.EvalSymlinks(repoB)

	// 6. Unauthorized user Bob pulls -> sees 1 pointer in Git, but 0 accessible sessions!
	spoolB, _ := OpenSpool(repoB)
	claudeB := filepath.Join(t.TempDir(), "claude-b")
	engBob := &Engine{
		RepoRoot: canonicalRepoB,
		Config: &EffectiveConfig{
			ServerURL: ts.URL,
			APIKey:    bobKey,
			Dirs:      adapter.DirOverrides{ClaudeDir: claudeB},
		},
		Registry: adapter.DefaultRegistry(adapter.DirOverrides{ClaudeDir: claudeB}),
		Spool:    spoolB,
		Out:      &bytes.Buffer{},
		Err:      &bytes.Buffer{},
	}
	bobPull, err := engBob.Pull(PullOptions{Restore: true})
	if err != nil {
		t.Fatalf("Bob Pull: %v", err)
	}
	if bobPull.PointersFound != 1 || bobPull.Accessible != 0 {
		t.Fatalf("expected 1 pointer & 0 accessible for Bob, got %+v", bobPull)
	}

	// 7. Alice pulls on Device B with her API key + E2EE passphrase -> session restored with remapped path & redacted secret!
	engAliceB := &Engine{
		RepoRoot: canonicalRepoB,
		Config: &EffectiveConfig{
			ServerURL:     ts.URL,
			APIKey:        aliceKey,
			EncryptionKey: "my-e2ee-secret",
			Dirs:          adapter.DirOverrides{ClaudeDir: claudeB},
		},
		Registry: adapter.DefaultRegistry(adapter.DirOverrides{ClaudeDir: claudeB}),
		Spool:    spoolB,
		Out:      &bytes.Buffer{},
		Err:      &bytes.Buffer{},
	}
	alicePull, err := engAliceB.Pull(PullOptions{Restore: true})
	if err != nil {
		t.Fatalf("Alice Device B Pull: %v", err)
	}
	if alicePull.Accessible != 1 || len(alicePull.Restored) != 1 {
		t.Fatalf("expected 1 restored session on Device B, got %+v", alicePull)
	}
	restoredData, err := os.ReadFile(alicePull.Restored[0].RestoredPath)
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if !strings.Contains(string(restoredData), canonicalRepoB) || strings.Contains(string(restoredData), canonicalRepoA) {
		t.Fatalf("expected path remapped to Device B (%s), got:\n%s", canonicalRepoB, string(restoredData))
	}
	if strings.Contains(string(restoredData), "sk-ant-") {
		t.Fatalf("expected secret redacted before upload, still found in restored file")
	}

	// 8. Verify hooks install & uninstall preserve user hooks cleanly
	hooksDir, err := InstallHooks(repoB)
	if err != nil {
		t.Fatalf("InstallHooks: %v", err)
	}
	_, st, err := HookStatus(repoB)
	if err != nil || !st["pre-commit"] || !st["pre-push"] {
		t.Fatalf("expected hooks installed in %s, got %+v err=%v", hooksDir, st, err)
	}
	if err := UninstallHooks(repoB); err != nil {
		t.Fatalf("UninstallHooks: %v", err)
	}
	_, st, _ = HookStatus(repoB)
	if st["pre-commit"] || st["pre-push"] {
		t.Fatalf("expected hooks uninstalled, got %+v", st)
	}
}

func TestInjectCommitTrailersEdgeCases(t *testing.T) {
	refs := []PendingRef{{Ref: "ags_1111", RevisionID: "rev_2222"}}

	// Case 1: Conventional Commit subject must get a blank line before trailer
	p1 := filepath.Join(t.TempDir(), "msg1")
	_ = os.WriteFile(p1, []byte("fix: handle nil pointer\n"), 0o644)
	if err := InjectCommitTrailers(p1, refs); err != nil {
		t.Fatalf("InjectCommitTrailers p1: %v", err)
	}
	got1, _ := os.ReadFile(p1)
	want1 := "fix: handle nil pointer\n\nAgsync-Session: ags_1111@rev_2222\n"
	if string(got1) != want1 {
		t.Fatalf("p1 mismatch:\ngot:  %q\nwant: %q", string(got1), want1)
	}

	// Case 2: Existing trailer paragraph must append without extra blank line
	p2 := filepath.Join(t.TempDir(), "msg2")
	_ = os.WriteFile(p2, []byte("feat: add auth\n\nSigned-off-by: Alice <alice@example.com>\n"), 0o644)
	if err := InjectCommitTrailers(p2, refs); err != nil {
		t.Fatalf("InjectCommitTrailers p2: %v", err)
	}
	got2, _ := os.ReadFile(p2)
	want2 := "feat: add auth\n\nSigned-off-by: Alice <alice@example.com>\nAgsync-Session: ags_1111@rev_2222\n"
	if string(got2) != want2 {
		t.Fatalf("p2 mismatch:\ngot:  %q\nwant: %q", string(got2), want2)
	}
}

func TestFilePointerMode(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "file-mode-repo")
	_ = os.MkdirAll(repo, 0o755)
	runGitCmd(t, repo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "README.md"), []byte("# test\n"), 0o644)
	runGitCmd(t, repo, "add", "README.md")
	runGitCmd(t, repo, "commit", "-m", "init")

	relPath, err := WriteFilePointer(repo, "ags_abcdef01", "rev_12345678")
	if err != nil {
		t.Fatalf("WriteFilePointer: %v", err)
	}
	if relPath != ".agsync/refs/ags_abcdef01.json" {
		t.Fatalf("unexpected relPath: %q", relPath)
	}
	raw, _ := os.ReadFile(filepath.Join(repo, relPath))
	if strings.Contains(string(raw), "title") || strings.Contains(string(raw), "claude") {
		t.Fatalf("pointer file should be strictly opaque, got:\n%s", string(raw))
	}

	pointers, err := DiscoverRepoPointers(repo, "")
	if err != nil {
		t.Fatalf("DiscoverRepoPointers: %v", err)
	}
	if len(pointers) != 1 || pointers[0].Ref != "ags_abcdef01" || pointers[0].Revision != "rev_12345678" || pointers[0].Source != PointerModeFile {
		t.Fatalf("unexpected pointers: %+v", pointers)
	}
}
