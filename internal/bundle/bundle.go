package bundle

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"
)

const (
	FormatVersion     = 1
	RepoRootToken     = "{{AGSYNC_REPO_ROOT}}"
	MaxUnpackedBytes  = 256 * 1024 * 1024 // 256 MiB safety cap on extraction
	manifestEntryPath = "manifest.json"
	canonEntryPath    = "canonical.jsonl"
)

// Manifest captures portable metadata for a bundled coding agent session.
type Manifest struct {
	Version          int               `json:"version"`
	Agent            string            `json:"agent"`
	NativeSessionID  string            `json:"native_session_id"`
	Title            string            `json:"title,omitempty"`
	OriginalRepoRoot string            `json:"original_repo_root,omitempty"`
	OriginalRelPath  string            `json:"original_rel_path,omitempty"`
	CreatedAt        time.Time         `json:"created_at,omitempty"`
	UpdatedAt        time.Time         `json:"updated_at,omitempty"`
	Redacted         bool              `json:"redacted"`
	RedactionCount   int               `json:"redaction_count,omitempty"`
	Extra            map[string]string `json:"extra,omitempty"`
}

// CanonicalEvent is an agent-agnostic transcript item used by `agsync view`.
type CanonicalEvent struct {
	Timestamp time.Time `json:"timestamp,omitempty"`
	Role      string    `json:"role"` // user, assistant, tool, system
	Kind      string    `json:"kind"` // message, tool_call, tool_result
	Name      string    `json:"name,omitempty"`
	Model     string    `json:"model,omitempty"`
	Content   string    `json:"content"`
}

// FileEntry is a single file embedded in the session bundle (typically under "raw/").
type FileEntry struct {
	Path string
	Data []byte
	Mode int64
}

// PackOptions controls optional redaction and encryption when packing a bundle.
type PackOptions struct {
	RedactSecrets bool
	EncryptionKey string
}

// UnpackedBundle holds the extracted contents of a session archive.
type UnpackedBundle struct {
	Manifest  Manifest
	Canonical []CanonicalEvent
	Files     []FileEntry
	Encrypted bool
}

// Pack builds a deterministic tar.gz bundle (optionally encrypted) and returns
// the final bytes along with their SHA-256 hex digest.
func Pack(manifest Manifest, canonical []CanonicalEvent, files []FileEntry, opts PackOptions) ([]byte, string, error) {
	manifest.Version = FormatVersion
	manifest.Redacted = opts.RedactSecrets

	redactionTotal := 0
	if opts.RedactSecrets && manifest.Title != "" {
		t, n := RedactText(manifest.Title)
		manifest.Title = t
		redactionTotal += n
	}

	processedCanonical := make([]CanonicalEvent, len(canonical))
	for i, ev := range canonical {
		if opts.RedactSecrets {
			c, n := RedactText(ev.Content)
			ev.Content = c
			redactionTotal += n
		}
		processedCanonical[i] = ev
	}

	processedFiles := make([]FileEntry, 0, len(files))
	for _, f := range files {
		cleanPath, err := sanitizeArchivePath(f.Path)
		if err != nil {
			return nil, "", fmt.Errorf("invalid archive path %q: %w", f.Path, err)
		}
		data := f.Data
		if opts.RedactSecrets && IsTextFilePath(cleanPath) {
			redacted, n := RedactText(string(data))
			if n > 0 {
				data = []byte(redacted)
				redactionTotal += n
			}
		}
		mode := f.Mode
		if mode == 0 {
			mode = 0o600
		}
		processedFiles = append(processedFiles, FileEntry{
			Path: cleanPath,
			Data: data,
			Mode: mode,
		})
	}
	manifest.RedactionCount = redactionTotal

	sort.Slice(processedFiles, func(i, j int) bool {
		return processedFiles[i].Path < processedFiles[j].Path
	})

	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, "", fmt.Errorf("marshal manifest: %w", err)
	}
	manifestJSON = append(manifestJSON, '\n')

	var canonBuf bytes.Buffer
	for _, ev := range processedCanonical {
		line, err := json.Marshal(ev)
		if err != nil {
			return nil, "", fmt.Errorf("marshal canonical event: %w", err)
		}
		canonBuf.Write(line)
		canonBuf.WriteByte('\n')
	}

	var rawTarGz bytes.Buffer
	gz, err := gzip.NewWriterLevel(&rawTarGz, gzip.DefaultCompression)
	if err != nil {
		return nil, "", err
	}
	gz.ModTime = time.Unix(0, 0).UTC()
	tw := tar.NewWriter(gz)

	fixedTime := time.Unix(0, 0).UTC()
	writeEntry := func(name string, data []byte, mode int64) error {
		hdr := &tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     int64(len(data)),
			ModTime:  fixedTime,
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	if err := writeEntry(manifestEntryPath, manifestJSON, 0o644); err != nil {
		return nil, "", err
	}
	if canonBuf.Len() > 0 {
		if err := writeEntry(canonEntryPath, canonBuf.Bytes(), 0o644); err != nil {
			return nil, "", err
		}
	}
	for _, f := range processedFiles {
		if err := writeEntry(f.Path, f.Data, f.Mode); err != nil {
			return nil, "", err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	if err := gz.Close(); err != nil {
		return nil, "", err
	}

	payload := rawTarGz.Bytes()
	if opts.EncryptionKey != "" {
		enc, err := Encrypt(payload, opts.EncryptionKey)
		if err != nil {
			return nil, "", err
		}
		payload = enc
	}

	sum := sha256.Sum256(payload)
	return payload, hex.EncodeToString(sum[:]), nil
}

// Unpack decrypts (when encrypted) and extracts a session bundle.
func Unpack(blob []byte, encryptionKey string) (*UnpackedBundle, error) {
	encrypted := IsEncrypted(blob)
	raw := blob
	if encrypted {
		dec, err := Decrypt(blob, encryptionKey)
		if err != nil {
			return nil, err
		}
		raw = dec
	}

	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("open gzip stream: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	out := &UnpackedBundle{Encrypted: encrypted}
	var totalRead int64
	foundManifest := false

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar header: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		cleanPath, err := sanitizeArchivePath(hdr.Name)
		if err != nil {
			return nil, fmt.Errorf("unsafe tar path %q: %w", hdr.Name, err)
		}
		if hdr.Size < 0 || totalRead+hdr.Size > MaxUnpackedBytes {
			return nil, fmt.Errorf("bundle exceeds maximum unpacked size (%d bytes)", MaxUnpackedBytes)
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", cleanPath, err)
		}
		if int64(len(data)) > hdr.Size {
			return nil, fmt.Errorf("entry %s exceeded declared size", cleanPath)
		}
		totalRead += int64(len(data))

		switch cleanPath {
		case manifestEntryPath:
			if err := json.Unmarshal(data, &out.Manifest); err != nil {
				return nil, fmt.Errorf("parse manifest.json: %w", err)
			}
			foundManifest = true
		case canonEntryPath:
			events, err := parseCanonicalJSONL(data)
			if err != nil {
				return nil, fmt.Errorf("parse canonical.jsonl: %w", err)
			}
			out.Canonical = events
		default:
			out.Files = append(out.Files, FileEntry{
				Path: cleanPath,
				Data: data,
				Mode: hdr.Mode,
			})
		}
	}

	if !foundManifest {
		return nil, errors.New("bundle missing manifest.json")
	}
	return out, nil
}

func parseCanonicalJSONL(data []byte) ([]CanonicalEvent, error) {
	var events []CanonicalEvent
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev CanonicalEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, sc.Err()
}

func sanitizeArchivePath(p string) (string, error) {
	p = strings.ReplaceAll(p, "\\", "/")
	clean := path.Clean(strings.TrimPrefix(p, "/"))
	if clean == "." || clean == "" || strings.HasPrefix(clean, "..") || strings.Contains(clean, "/../") {
		return "", errors.New("path escapes archive root")
	}
	return clean, nil
}

// ReplaceRepoRoot rewrites occurrences of oldRoot with newRoot in UTF-8 text.
// Handles both plain paths and JSON-escaped forward/backslash variants.
func ReplaceRepoRoot(text, oldRoot, newRoot string) string {
	if oldRoot == "" || newRoot == "" || oldRoot == newRoot {
		return text
	}
	out := strings.ReplaceAll(text, oldRoot, newRoot)
	// Also handle file:// URI encoding if oldRoot had spaces.
	oldURI := strings.ReplaceAll(oldRoot, " ", "%20")
	newURI := strings.ReplaceAll(newRoot, " ", "%20")
	if oldURI != oldRoot {
		out = strings.ReplaceAll(out, oldURI, newURI)
	}
	return out
}
