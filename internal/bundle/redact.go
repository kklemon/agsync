package bundle

import (
	"path/filepath"
	"regexp"
	"strings"
)

type redactRule struct {
	name string
	re   *regexp.Regexp
	repl string
}

var secretRules = []redactRule{
	{
		name: "private_key",
		re:   regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl: "[REDACTED:PRIVATE_KEY]",
	},
	{
		name: "anthropic_key",
		re:   regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),
		repl: "[REDACTED:ANTHROPIC_KEY]",
	},
	{
		name: "openai_key",
		re:   regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{24,}\b`),
		repl: "[REDACTED:OPENAI_KEY]",
	},
	{
		name: "agsync_key",
		re:   regexp.MustCompile(`\bags_live_[A-Za-z0-9_-]{16,}\b`),
		repl: "[REDACTED:AGSYNC_KEY]",
	},
	{
		name: "github_token",
		re:   regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{30,}\b|\bgithub_pat_[A-Za-z0-9_]{30,}\b`),
		repl: "[REDACTED:GITHUB_TOKEN]",
	},
	{
		name: "aws_access_key",
		re:   regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		repl: "[REDACTED:AWS_ACCESS_KEY]",
	},
	{
		name: "google_api_key",
		re:   regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		repl: "[REDACTED:GOOGLE_API_KEY]",
	},
	{
		name: "slack_token",
		re:   regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		repl: "[REDACTED:SLACK_TOKEN]",
	},
	{
		name: "stripe_key",
		re:   regexp.MustCompile(`\b(?:sk|rk)_live_[0-9A-Za-z]{20,}\b`),
		repl: "[REDACTED:STRIPE_KEY]",
	},
	{
		name: "bearer_token",
		re:   regexp.MustCompile(`(?i)(Authorization["']?\s*[:=]\s*["']?Bearer\s+)[A-Za-z0-9._~+/=-]{20,}`),
		repl: "${1}[REDACTED:BEARER_TOKEN]",
	},
}

// RedactText scrubs well-known secret patterns from UTF-8 text and reports how many
// replacements were made.
func RedactText(input string) (string, int) {
	out := input
	total := 0
	for _, r := range secretRules {
		matches := r.re.FindAllStringIndex(out, -1)
		if len(matches) == 0 {
			continue
		}
		total += len(matches)
		out = r.re.ReplaceAllString(out, r.repl)
	}
	return out, total
}

// IsTextFilePath returns true for file extensions safe for text-level redaction and path rewriting.
func IsTextFilePath(relPath string) bool {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".jsonl", ".json", ".md", ".txt", ".pbtxt", ".yaml", ".yml", ".toml", ".log":
		return true
	default:
		return false
	}
}
