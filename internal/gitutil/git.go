package gitutil

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const ZeroSHA = "0000000000000000000000000000000000000000"

// CommitTrailerRef represents an Agsync-Session trailer parsed from a commit.
type CommitTrailerRef struct {
	CommitSHA string
	Ref       string
	Revision  string
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// CanonicalPath cleans a filesystem path and resolves symlinks where possible.
func CanonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

// RepoRoot returns the canonical top-level directory of the git repository.
func RepoRoot(dir string) (string, error) {
	out, err := runGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return CanonicalPath(out), nil
}

// GitDir returns the absolute path to the .git directory (worktree-aware).
func GitDir(dir string) (string, error) {
	out, err := runGit(dir, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(out) {
		base := dir
		if base == "" {
			if wd, err := os.Getwd(); err == nil {
				base = wd
			}
		}
		out = filepath.Join(base, out)
	}
	return filepath.Clean(out), nil
}

// HooksDir returns the directory git uses for hooks in this repository.
func HooksDir(dir string) (string, error) {
	if custom, err := runGit(dir, "config", "--get", "core.hooksPath"); err == nil && custom != "" {
		if !filepath.IsAbs(custom) {
			root, rerr := RepoRoot(dir)
			if rerr == nil {
				custom = filepath.Join(root, custom)
			}
		}
		return filepath.Clean(custom), nil
	}
	common, err := runGit(dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(common) {
		base := dir
		if base == "" {
			if wd, err := os.Getwd(); err == nil {
				base = wd
			}
		}
		common = filepath.Join(base, common)
	}
	return filepath.Join(filepath.Clean(common), "hooks"), nil
}

// StagedFiles returns repo-relative paths currently staged for commit.
func StagedFiles(repoRoot string) ([]string, error) {
	out, err := runGit(repoRoot, "diff", "--cached", "--name-only")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	lines := strings.Split(out, "\n")
	res := make([]string, 0, len(lines))
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l != "" {
			res = append(res, l)
		}
	}
	return res, nil
}

// HeadCommit returns the current HEAD commit SHA, or "" if the repo has no commits yet.
func HeadCommit(repoRoot string) (string, error) {
	out, err := runGit(repoRoot, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", nil
	}
	return out, nil
}

// CurrentBranch returns the active branch name (or "HEAD" if detached).
func CurrentBranch(repoRoot string) string {
	out, err := runGit(repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	return out
}

// LastCommitTime returns the timestamp of HEAD, or zero time if no commits exist.
func LastCommitTime(repoRoot string) time.Time {
	out, err := runGit(repoRoot, "log", "-1", "--format=%ct")
	if err != nil || out == "" {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// AddPath stages a file relative to repoRoot.
func AddPath(repoRoot, relPath string) error {
	_, err := runGit(repoRoot, "add", "--", relPath)
	return err
}

// RepoFingerprint returns a stable, privacy-preserving identifier for the repository.
// It hashes the normalized origin URL when available so two checkouts of the same repo
// on different machines produce the same fingerprint without exposing local paths or credentials.
func RepoFingerprint(repoRoot string) string {
	if remote, err := runGit(repoRoot, "config", "--get", "remote.origin.url"); err == nil && remote != "" {
		norm := normalizeRemoteURL(remote)
		sum := sha256.Sum256([]byte("remote:" + norm))
		return hex.EncodeToString(sum[:8])
	}
	if rootCommits, err := runGit(repoRoot, "rev-list", "--max-parents=0", "HEAD"); err == nil && rootCommits != "" {
		first := strings.Split(rootCommits, "\n")[0]
		sum := sha256.Sum256([]byte("root:" + strings.TrimSpace(first)))
		return hex.EncodeToString(sum[:8])
	}
	sum := sha256.Sum256([]byte("name:" + filepath.Base(repoRoot)))
	return hex.EncodeToString(sum[:8])
}

func normalizeRemoteURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, ".git")
	// Convert SCP-style git@host:org/repo to host/org/repo
	if !strings.Contains(s, "://") && strings.Contains(s, ":") {
		parts := strings.SplitN(s, ":", 2)
		host := parts[0]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		return strings.ToLower(host) + "/" + strings.TrimPrefix(parts[1], "/")
	}
	if u, err := url.Parse(s); err == nil && u.Host != "" {
		return strings.ToLower(u.Host) + "/" + strings.TrimPrefix(u.Path, "/")
	}
	return strings.ToLower(s)
}

// ScanTrailers inspects git commits in revRange (or HEAD if empty) for trailers
// matching trailerKey (e.g. "Agsync-Session") with values formatted as "<ref>" or "<ref>@<rev>".
func ScanTrailers(repoRoot, revRange, trailerKey string) ([]CommitTrailerRef, error) {
	if head, _ := HeadCommit(repoRoot); head == "" {
		return nil, nil
	}
	args := []string{"log", "--format=%H%x1f%(trailers:key=" + trailerKey + ",valueonly=true,separator=%x1e)%x1d"}
	if revRange != "" {
		args = append(args, revRange)
	} else {
		args = append(args, "HEAD")
	}
	out, err := runGit(repoRoot, args...)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	var refs []CommitTrailerRef
	for _, rec := range strings.Split(out, "\x1d") {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 2)
		if len(parts) != 2 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		vals := strings.TrimSpace(parts[1])
		if vals == "" {
			continue
		}
		for _, val := range strings.Split(vals, "\x1e") {
			val = strings.TrimSpace(val)
			if val == "" {
				continue
			}
			ref, rev := ParseTrailerValue(val)
			if ref != "" {
				refs = append(refs, CommitTrailerRef{
					CommitSHA: sha,
					Ref:       ref,
					Revision:  rev,
				})
			}
		}
	}
	return refs, nil
}

// ParseTrailerValue parses "<ref>@<rev>" or "<ref>".
func ParseTrailerValue(val string) (ref, rev string) {
	val = strings.TrimSpace(val)
	if idx := strings.IndexByte(val, '@'); idx >= 0 {
		return strings.TrimSpace(val[:idx]), strings.TrimSpace(val[idx+1:])
	}
	return val, ""
}

// ParsePrePushRanges reads git's pre-push stdin and returns rev ranges being pushed.
func ParsePrePushRanges(r io.Reader) ([]string, error) {
	if r == nil {
		return nil, nil
	}
	var ranges []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		localSHA := fields[1]
		remoteSHA := fields[3]
		if localSHA == ZeroSHA {
			// Branch deletion; nothing to upload.
			continue
		}
		if remoteSHA == ZeroSHA {
			ranges = append(ranges, localSHA)
		} else {
			ranges = append(ranges, remoteSHA+".."+localSHA)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return ranges, nil
}
