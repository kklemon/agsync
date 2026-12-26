package bundle

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPackUnpackPlainAndRedacted(t *testing.T) {
	m := Manifest{
		Agent:            "claude",
		NativeSessionID:  "sess-123",
		Title:            "Debug token sk-ant-api03-1234567890abcdefghijklmnop",
		OriginalRepoRoot: "/Users/alice/dev/repo",
		CreatedAt:        time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC),
		UpdatedAt:        time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC),
	}
	canon := []CanonicalEvent{
		{
			Timestamp: m.CreatedAt,
			Role:      "user",
			Kind:      "message",
			Content:   "Here is my key ghp_abcdefghijklmnopqrstuvwxyz0123456789 and AKIAIOSFODNN7EXAMPLE",
		},
	}
	files := []FileEntry{
		{
			Path: "raw/session.jsonl",
			Data: []byte(`{"text":"Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig"}` + "\n"),
		},
		{
			Path: "raw/binary.db",
			Data: []byte{0x53, 0x51, 0x4c, 0x69, 0x74, 0x65, 0x00, 0xff},
		},
	}

	blob, digest, err := Pack(m, canon, files, PackOptions{RedactSecrets: true})
	if err != nil {
		t.Fatalf("Pack failed: %v", err)
	}
	if len(digest) != 64 {
		t.Fatalf("expected 64-char sha256 hex digest, got %q", digest)
	}
	if IsEncrypted(blob) {
		t.Fatalf("expected unencrypted bundle")
	}

	// Deterministic packing: packing twice yields identical bytes & digest.
	blob2, digest2, err := Pack(m, canon, files, PackOptions{RedactSecrets: true})
	if err != nil {
		t.Fatalf("second Pack failed: %v", err)
	}
	if digest != digest2 || string(blob) != string(blob2) {
		t.Fatalf("expected deterministic bundle output")
	}

	unpacked, err := Unpack(blob, "")
	if err != nil {
		t.Fatalf("Unpack failed: %v", err)
	}
	if unpacked.Manifest.Agent != "claude" || unpacked.Manifest.NativeSessionID != "sess-123" {
		t.Fatalf("unexpected manifest: %+v", unpacked.Manifest)
	}
	if strings.Contains(unpacked.Manifest.Title, "sk-ant-") {
		t.Fatalf("expected Anthropic key redacted from title, got %q", unpacked.Manifest.Title)
	}
	if strings.Contains(unpacked.Canonical[0].Content, "ghp_") || strings.Contains(unpacked.Canonical[0].Content, "AKIA") {
		t.Fatalf("expected secrets redacted from canonical content, got %q", unpacked.Canonical[0].Content)
	}
	if unpacked.Manifest.RedactionCount < 4 {
		t.Fatalf("expected at least 4 redactions, got %d", unpacked.Manifest.RedactionCount)
	}
	var gotJSONL, gotBin []byte
	for _, f := range unpacked.Files {
		switch f.Path {
		case "raw/session.jsonl":
			gotJSONL = f.Data
		case "raw/binary.db":
			gotBin = f.Data
		}
	}
	if !strings.Contains(string(gotJSONL), "[REDACTED:BEARER_TOKEN]") {
		t.Fatalf("expected bearer token redacted in raw/session.jsonl, got %q", string(gotJSONL))
	}
	if len(gotBin) != 8 || gotBin[7] != 0xff {
		t.Fatalf("binary file was corrupted during pack/unpack: %v", gotBin)
	}
}

func TestPackUnpackEncrypted(t *testing.T) {
	m := Manifest{
		Agent:           "codex",
		NativeSessionID: "codex-1",
		Title:           "Private session",
	}
	files := []FileEntry{{Path: "raw/rollout.jsonl", Data: []byte(`{"msg":"top secret business logic"}`)}}

	blob, _, err := Pack(m, nil, files, PackOptions{EncryptionKey: "correct horse battery staple"})
	if err != nil {
		t.Fatalf("Pack encrypted failed: %v", err)
	}
	if !IsEncrypted(blob) {
		t.Fatalf("expected encrypted envelope header")
	}
	if strings.Contains(string(blob), "top secret business logic") {
		t.Fatalf("plaintext leaked into encrypted blob")
	}

	if _, err := Unpack(blob, ""); !errors.Is(err, ErrEncryptionKeyRequired) {
		t.Fatalf("expected ErrEncryptionKeyRequired, got %v", err)
	}
	if _, err := Unpack(blob, "wrong key"); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed, got %v", err)
	}

	unpacked, err := Unpack(blob, "correct horse battery staple")
	if err != nil {
		t.Fatalf("Unpack with right key failed: %v", err)
	}
	if !unpacked.Encrypted || unpacked.Manifest.Title != "Private session" {
		t.Fatalf("unexpected unpacked encrypted bundle: %+v", unpacked.Manifest)
	}
}
