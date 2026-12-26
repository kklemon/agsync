package adapter

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/agsync/agsync/internal/bundle"
)

func TestClaudeAdapterRoundTrip(t *testing.T) {
	srcClaude := filepath.Join(t.TempDir(), ".claude")
	dstClaude := filepath.Join(t.TempDir(), ".claude-dst")
	srcRepo := filepath.Join(t.TempDir(), "src-repo")
	dstRepo := filepath.Join(t.TempDir(), "dst-repo")
	_ = os.MkdirAll(srcRepo, 0o755)
	_ = os.MkdirAll(dstRepo, 0o755)

	encoded := EncodeClaudeProjectPath(srcRepo)
	projDir := filepath.Join(srcClaude, "projects", encoded)
	_ = os.MkdirAll(filepath.Join(projDir, "11111111-1111-1111-1111-111111111111", "subagents"), 0o755)

	lines := []string{
		`{"type":"ai-title","aiTitle":"Add feature X","sessionId":"11111111-1111-1111-1111-111111111111"}`,
		`{"type":"user","sessionId":"11111111-1111-1111-1111-111111111111","cwd":"` + srcRepo + `","timestamp":"2026-12-26T10:00:00Z","message":{"role":"user","content":"Implement feature X"}}`,
		`{"type":"assistant","sessionId":"11111111-1111-1111-1111-111111111111","cwd":"` + srcRepo + `","timestamp":"2026-12-26T10:01:00Z","message":{"role":"assistant","model":"claude-sonnet","content":[{"type":"text","text":"Working on it"},{"type":"tool_use","name":"Edit","input":{"file_path":"` + filepath.Join(srcRepo, "main.go") + `"}}]}}`,
	}
	sessFile := filepath.Join(projDir, "11111111-1111-1111-1111-111111111111.jsonl")
	if err := os.WriteFile(sessFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write claude fixture: %v", err)
	}
	_ = os.WriteFile(filepath.Join(projDir, "11111111-1111-1111-1111-111111111111", "subagents", "sub.jsonl"), []byte(`{"cwd":"`+srcRepo+`"}`+"\n"), 0o600)

	adp := NewClaudeAdapter(srcClaude)
	found, err := adp.Discover(srcRepo)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(found) != 1 {
		t.Fatalf("expected 1 claude session, got %d", len(found))
	}
	if found[0].Title != "Add feature X" {
		t.Fatalf("unexpected title: %q", found[0].Title)
	}
	if len(found[0].TouchedFiles) != 1 || found[0].TouchedFiles[0] != "main.go" {
		t.Fatalf("unexpected touched files: %v", found[0].TouchedFiles)
	}

	exp, err := adp.Export(found[0])
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(exp.Canonical) != 3 {
		t.Fatalf("expected 3 canonical events (user + text + tool_use), got %d", len(exp.Canonical))
	}

	blob, _, err := bundle.Pack(exp.Manifest, exp.Canonical, exp.Files, bundle.PackOptions{RedactSecrets: true})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	unpacked, err := bundle.Unpack(blob, "")
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	dstAdp := NewClaudeAdapter(dstClaude)
	res, err := dstAdp.Restore(unpacked, RestoreOptions{TargetRepoRoot: dstRepo})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredBytes, err := os.ReadFile(res.RestoredPath)
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if !strings.Contains(string(restoredBytes), dstRepo) || strings.Contains(string(restoredBytes), srcRepo) {
		t.Fatalf("expected repo path remapped to %q, got:\n%s", dstRepo, string(restoredBytes))
	}

	// Re-discover on destination machine!
	foundDst, err := dstAdp.Discover(dstRepo)
	if err != nil || len(foundDst) != 1 {
		t.Fatalf("expected restored session discoverable on dst machine, got len=%d err=%v", len(foundDst), err)
	}
}

func TestCodexAdapterRoundTrip(t *testing.T) {
	srcCodex := filepath.Join(t.TempDir(), ".codex")
	dstCodex := filepath.Join(t.TempDir(), ".codex-dst")
	srcRepo := filepath.Join(t.TempDir(), "src-repo")
	dstRepo := filepath.Join(t.TempDir(), "dst-repo")
	_ = os.MkdirAll(srcRepo, 0o755)
	_ = os.MkdirAll(dstRepo, 0o755)

	rolloutDir := filepath.Join(srcCodex, "sessions", "2026", "12", "14")
	_ = os.MkdirAll(rolloutDir, 0o755)
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-12-14T12-00-00-01a2-test.jsonl")

	lines := []string{
		`{"timestamp":"2026-12-14T11:00:00Z","type":"session_meta","payload":{"id":"01a2-test","cwd":"` + srcRepo + `","runtime_workspace_roots":["` + srcRepo + `"],"cli_version":"0.177.4","model_provider":"openai","source":"cli"}}`,
		`{"timestamp":"2026-12-14T11:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix bug in server.go"}]}}`,
		`{"timestamp":"2026-12-14T11:00:02Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch\n*** Update File: pkg/server.go\n*** End Patch"}}`,
		`{"timestamp":"2026-12-14T11:00:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Patched pkg/server.go"}]}}`,
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write codex fixture: %v", err)
	}
	_ = os.WriteFile(filepath.Join(srcCodex, "session_index.jsonl"), []byte(`{"id":"01a2-test","thread_name":"Fix server bug","updated_at":"2026-12-14T11:00:03Z"}`+"\n"), 0o600)

	adp := NewCodexAdapter(srcCodex)
	found, err := adp.Discover(srcRepo)
	if err != nil || len(found) != 1 {
		t.Fatalf("Discover codex: len=%d err=%v", len(found), err)
	}
	if found[0].Title != "Fix server bug" {
		t.Fatalf("unexpected codex title: %q", found[0].Title)
	}
	if len(found[0].TouchedFiles) != 1 || found[0].TouchedFiles[0] != "pkg/server.go" {
		t.Fatalf("unexpected codex touched files: %v", found[0].TouchedFiles)
	}

	exp, err := adp.Export(found[0])
	if err != nil {
		t.Fatalf("Export codex: %v", err)
	}
	blob, _, err := bundle.Pack(exp.Manifest, exp.Canonical, exp.Files, bundle.PackOptions{RedactSecrets: true})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	unpacked, err := bundle.Unpack(blob, "")
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	dstAdp := NewCodexAdapter(dstCodex)
	res, err := dstAdp.Restore(unpacked, RestoreOptions{TargetRepoRoot: dstRepo})
	if err != nil {
		t.Fatalf("Restore codex: %v", err)
	}
	data, _ := os.ReadFile(res.RestoredPath)
	if !strings.Contains(string(data), dstRepo) || strings.Contains(string(data), srcRepo) {
		t.Fatalf("expected dstRepo in restored rollout, got:\n%s", string(data))
	}
	foundDst, err := dstAdp.Discover(dstRepo)
	if err != nil || len(foundDst) != 1 {
		t.Fatalf("expected restored codex session discoverable, len=%d err=%v", len(foundDst), err)
	}
}

func TestAntigravityAdapterRoundTrip(t *testing.T) {
	srcAG := filepath.Join(t.TempDir(), "ag-src")
	dstAG := filepath.Join(t.TempDir(), "ag-dst")
	srcRepo := filepath.Join(t.TempDir(), "src-repo")
	dstRepo := filepath.Join(t.TempDir(), "dst-repo")
	_ = os.MkdirAll(srcRepo, 0o755)
	_ = os.MkdirAll(dstRepo, 0o755)

	convID := "22222222-2222-2222-2222-222222222222"
	_ = os.MkdirAll(filepath.Join(srcAG, "conversations"), 0o755)
	_ = os.MkdirAll(filepath.Join(srcAG, "annotations"), 0o755)
	_ = os.MkdirAll(filepath.Join(srcAG, "brain", convID, ".system_generated", "logs"), 0o755)

	// Create WAL-mode conversation SQLite DB
	convDBPath := filepath.Join(srcAG, "conversations", convID+".db")
	convDB, err := sql.Open("sqlite", "file:"+convDBPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatalf("open convDB: %v", err)
	}
	_, err = convDB.Exec(`CREATE TABLE trajectory_meta (trajectory_id TEXT PRIMARY KEY, cascade_id TEXT); INSERT INTO trajectory_meta VALUES ('t1', ?);`, convID)
	if err != nil {
		t.Fatalf("init convDB: %v", err)
	}
	// Keep convDB open during export to verify live WAL snapshotting!
	defer convDB.Close()

	// Create conversation_summaries.db
	sumDBPath := filepath.Join(srcAG, "conversation_summaries.db")
	sumDB, err := sql.Open("sqlite", "file:"+sumDBPath)
	if err != nil {
		t.Fatalf("open sumDB: %v", err)
	}
	uris, _ := json.Marshal([]string{"file://" + srcRepo})
	_, err = sumDB.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT "",
			preview TEXT NOT NULL DEFAULT "",
			step_count INTEGER NOT NULL DEFAULT 0,
			last_modified_time DATETIME NOT NULL,
			workspace_uris TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT "",
			last_user_input_time DATETIME NOT NULL,
			app_data_dir TEXT NOT NULL DEFAULT "",
			non_top_level NUMERIC NOT NULL DEFAULT 0
		);
		INSERT INTO conversation_summaries VALUES (?, 'Build agsync MVP', 'Build agsync MVP', 4, '2026-12-26 17:30:00+00:00', ?, 'CASCADE_RUN_STATUS_IDLE', '2026-12-26 17:30:00+00:00', 'antigravity-cli', 0);
	`, convID, string(uris))
	if err != nil {
		t.Fatalf("init sumDB: %v", err)
	}
	sumDB.Close()

	_ = os.WriteFile(filepath.Join(srcAG, "annotations", convID+".pbtxt"), []byte(`title:"Build agsync MVP"`), 0o644)
	transcript := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-26T17:14:12Z","content":"<USER_REQUEST>\nBuild MVP in ` + srcRepo + `/cmd/main.go\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","model":"gemini-neon","created_at":"2026-12-26T17:14:15Z","content":"Designing the MVP"}` + "\n"
	_ = os.WriteFile(filepath.Join(srcAG, "brain", convID, ".system_generated", "logs", "transcript.jsonl"), []byte(transcript), 0o644)

	adp := NewAntigravityAdapter(srcAG)
	found, err := adp.Discover(srcRepo)
	if err != nil || len(found) != 1 {
		t.Fatalf("Discover antigravity: len=%d err=%v", len(found), err)
	}
	if found[0].Title != "Build agsync MVP" {
		t.Fatalf("unexpected antigravity title: %q", found[0].Title)
	}
	if len(found[0].TouchedFiles) != 1 || found[0].TouchedFiles[0] != "cmd/main.go" {
		t.Fatalf("unexpected antigravity touched files: %v", found[0].TouchedFiles)
	}

	exp, err := adp.Export(found[0])
	if err != nil {
		t.Fatalf("Export antigravity: %v", err)
	}
	if len(exp.Canonical) != 2 {
		t.Fatalf("expected 2 canonical events, got %d", len(exp.Canonical))
	}

	blob, _, err := bundle.Pack(exp.Manifest, exp.Canonical, exp.Files, bundle.PackOptions{RedactSecrets: true})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	unpacked, err := bundle.Unpack(blob, "")
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}

	// Pre-create empty destination summary DB to verify summary upsert
	_ = os.MkdirAll(dstAG, 0o755)
	dstSumDB, _ := sql.Open("sqlite", "file:"+filepath.Join(dstAG, "conversation_summaries.db"))
	_, _ = dstSumDB.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT "",
			preview TEXT NOT NULL DEFAULT "",
			step_count INTEGER NOT NULL DEFAULT 0,
			last_modified_time DATETIME NOT NULL,
			workspace_uris TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT "",
			last_user_input_time DATETIME NOT NULL,
			app_data_dir TEXT NOT NULL DEFAULT "",
			non_top_level NUMERIC NOT NULL DEFAULT 0
		);`)
	dstSumDB.Close()

	dstAdp := NewAntigravityAdapter(dstAG)
	res, err := dstAdp.Restore(unpacked, RestoreOptions{TargetRepoRoot: dstRepo})
	if err != nil {
		t.Fatalf("Restore antigravity: %v", err)
	}

	// Verify restored SQLite DB is readable and has trajectory_meta row
	checkDB, err := sql.Open("sqlite", "file:"+res.RestoredPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	var gotCascade string
	if err := checkDB.QueryRow(`SELECT cascade_id FROM trajectory_meta WHERE trajectory_id = 't1'`).Scan(&gotCascade); err != nil || gotCascade != convID {
		t.Fatalf("restored conversation DB invalid: got=%q err=%v", gotCascade, err)
	}
	checkDB.Close()

	// Verify transcript path rewritten & discoverable on dst machine
	dstTranscript, _ := os.ReadFile(filepath.Join(dstAG, "brain", convID, ".system_generated", "logs", "transcript.jsonl"))
	if !strings.Contains(string(dstTranscript), dstRepo) || strings.Contains(string(dstTranscript), srcRepo) {
		t.Fatalf("expected dstRepo in restored transcript, got:\n%s", string(dstTranscript))
	}

	foundDst, err := dstAdp.Discover(dstRepo)
	if err != nil || len(foundDst) != 1 {
		t.Fatalf("expected restored antigravity session discoverable, len=%d err=%v", len(foundDst), err)
	}
}
