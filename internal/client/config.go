package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agsync/agsync/internal/adapter"
)

const (
	PointerModeTrailer = "trailer"
	PointerModeFile    = "file"
)

// GlobalConfig stores user-level credentials and defaults (typically ~/.config/agsync/config.json).
type GlobalConfig struct {
	ServerURL      string   `json:"server_url"`
	APIKey         string   `json:"api_key"`
	EncryptionKey  string   `json:"encryption_key,omitempty"`
	RedactSecrets  *bool    `json:"redact_secrets,omitempty"`
	Agents         []string `json:"agents,omitempty"`
	ClaudeDir      string   `json:"claude_dir,omitempty"`
	CodexDir       string   `json:"codex_dir,omitempty"`
	AntigravityDir string   `json:"antigravity_dir,omitempty"`
}

// RepoConfig stores repository-level sync settings (.agsync/config.json).
type RepoConfig struct {
	PointerMode   string   `json:"pointer_mode,omitempty"`   // "trailer" (default) or "file"
	SyncOnCommit  bool     `json:"sync_on_commit,omitempty"` // default false (syncs on pre-push)
	LookbackHours int      `json:"lookback_hours,omitempty"` // default 24; -1 disables age filter
	Agents        []string `json:"agents,omitempty"`
}

// EffectiveConfig merges global config, repo config, and environment overrides.
type EffectiveConfig struct {
	ServerURL     string
	APIKey        string
	EncryptionKey string
	RedactSecrets bool
	PointerMode   string
	SyncOnCommit  bool
	LookbackHours int
	Agents        []string
	Dirs          adapter.DirOverrides
}

// GlobalConfigPath returns the path to the user-level config file.
func GlobalConfigPath() (string, error) {
	if env := os.Getenv("AGSYNC_CONFIG"); env != "" {
		return env, nil
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "agsync", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "agsync", "config.json"), nil
}

// RepoConfigPath returns the path to the repo-level config file.
func RepoConfigPath(repoRoot string) string {
	return filepath.Join(repoRoot, ".agsync", "config.json")
}

// LoadGlobalConfig loads ~/.config/agsync/config.json (returns empty config if not found).
func LoadGlobalConfig() (*GlobalConfig, error) {
	p, err := GlobalConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &GlobalConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	var cfg GlobalConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return &cfg, nil
}

// SaveGlobalConfig persists global config with 0600 permissions.
func SaveGlobalConfig(cfg *GlobalConfig) error {
	p, err := GlobalConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(p, data, 0o600)
}

// LoadRepoConfig loads .agsync/config.json if present.
func LoadRepoConfig(repoRoot string) (*RepoConfig, error) {
	p := RepoConfigPath(repoRoot)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return &RepoConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	var cfg RepoConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	return &cfg, nil
}

// SaveRepoConfig persists .agsync/config.json.
func SaveRepoConfig(repoRoot string, cfg *RepoConfig) error {
	p := RepoConfigPath(repoRoot)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(p, data, 0o644)
}

// LoadEffectiveConfig merges global config, repo config, and env vars.
func LoadEffectiveConfig(repoRoot string) (*EffectiveConfig, error) {
	gc, err := LoadGlobalConfig()
	if err != nil {
		return nil, err
	}
	var rc *RepoConfig
	if repoRoot != "" {
		rc, err = LoadRepoConfig(repoRoot)
		if err != nil {
			return nil, err
		}
	} else {
		rc = &RepoConfig{}
	}

	redact := true
	if gc.RedactSecrets != nil {
		redact = *gc.RedactSecrets
	}

	eff := &EffectiveConfig{
		ServerURL:     strings.TrimRight(gc.ServerURL, "/"),
		APIKey:        gc.APIKey,
		EncryptionKey: gc.EncryptionKey,
		RedactSecrets: redact,
		PointerMode:   rc.PointerMode,
		SyncOnCommit:  rc.SyncOnCommit,
		LookbackHours: rc.LookbackHours,
		Agents:        rc.Agents,
		Dirs: adapter.DirOverrides{
			ClaudeDir:      gc.ClaudeDir,
			CodexDir:       gc.CodexDir,
			AntigravityDir: gc.AntigravityDir,
		},
	}

	if len(eff.Agents) == 0 {
		eff.Agents = gc.Agents
	}
	if eff.PointerMode == "" {
		eff.PointerMode = PointerModeTrailer
	}
	if eff.LookbackHours == 0 {
		eff.LookbackHours = 24
	}

	if v := strings.TrimRight(os.Getenv("AGSYNC_SERVER_URL"), "/"); v != "" {
		eff.ServerURL = v
	}
	if v := os.Getenv("AGSYNC_API_KEY"); v != "" {
		eff.APIKey = v
	}
	if v := os.Getenv("AGSYNC_ENCRYPTION_KEY"); v != "" {
		eff.EncryptionKey = v
	}
	return eff, nil
}
