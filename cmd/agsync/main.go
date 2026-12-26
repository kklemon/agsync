package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agsync/agsync/internal/adapter"
	"github.com/agsync/agsync/internal/client"
	"github.com/agsync/agsync/internal/cliutil"
	"github.com/agsync/agsync/internal/gitutil"
)

var version = "0.1.0-dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	switch args[0] {
	case "login":
		return cmdLogin(args[1:])
	case "whoami":
		return cmdWhoAmI()
	case "init":
		return cmdInit(args[1:])
	case "hooks":
		return cmdHooks(args[1:])
	case "discover":
		return cmdDiscover(args[1:])
	case "push":
		return cmdPush(args[1:])
	case "pull":
		return cmdPull(args[1:])
	case "list", "ls":
		return cmdList(args[1:])
	case "view":
		return cmdView(args[1:])
	case "share":
		return cmdShare(args[1:])
	case "unshare":
		return cmdUnshare(args[1:])
	case "grants":
		return cmdGrants(args[1:])
	case "hook":
		return cmdHookInternal(args[1:])
	case "version", "-v", "--version":
		fmt.Printf("agsync %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage() {
	fmt.Print(`agsync — sync coding agent sessions (Claude Code, Codex, Antigravity) across devices via Git pointers

Usage:
  agsync login --server URL --key API_KEY [--encryption-key KEY]
                                      Configure server credentials & verify connection
  agsync whoami                       Verify authentication with the configured server
  agsync init [flags]                 Initialize repo config (.agsync/config.json) and install git hooks
  agsync hooks <install|uninstall|status>
                                      Manage git hooks in the current repository
  agsync discover [--agent NAME]      Discover local coding agent sessions for this repository
  agsync push [flags]                 Sync queued or matching local sessions to the server
  agsync pull [flags]                 Resolve repo pointers and restore accessible sessions locally
  agsync list [--remote] [--all-repos]
                                      List session pointers in this repo or remote sessions on server
  agsync view <ref> [--rev REV]       Display a synced session's canonical transcript
  agsync share <ref> --user USER      Grant another server user access to a private session
  agsync unshare <ref> --user USER    Revoke a user's access to a session
  agsync grants <ref>                 Show visibility and access grants for a session
  agsync version                      Print version

Environment overrides:
  AGSYNC_SERVER_URL      Override server URL
  AGSYNC_API_KEY         Override API key
  AGSYNC_ENCRYPTION_KEY  Enable/override client-side AES-256-GCM encryption key
  AGSYNC_DISABLED=1      Temporarily bypass git hooks
`)
}

func cmdLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	serverURL := fs.String("server", "", "agsync server URL (e.g. http://localhost:8080)")
	apiKey := fs.String("key", "", "API key generated on agsync-server")
	encKey := fs.String("encryption-key", "", "optional client-side encryption passphrase for zero-knowledge E2EE")
	noRedact := fs.Bool("no-redact", false, "disable local secret redaction before upload")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}
	if *serverURL == "" || *apiKey == "" {
		return fmt.Errorf("both --server and --key are required")
	}

	httpClient, err := client.NewHTTPClient(*serverURL, *apiKey)
	if err != nil {
		return err
	}
	who, err := httpClient.WhoAmI()
	if err != nil {
		return fmt.Errorf("authentication check failed: %w", err)
	}

	cfg, err := client.LoadGlobalConfig()
	if err != nil {
		cfg = &client.GlobalConfig{}
	}
	cfg.ServerURL = strings.TrimRight(*serverURL, "/")
	cfg.APIKey = strings.TrimSpace(*apiKey)
	if *encKey != "" {
		cfg.EncryptionKey = *encKey
	}
	redact := !*noRedact
	cfg.RedactSecrets = &redact

	if err := client.SaveGlobalConfig(cfg); err != nil {
		return err
	}
	cfgPath, _ := client.GlobalConfigPath()
	fmt.Printf("Logged in as %s (key=%s", who.Username, who.KeyID)
	if who.KeyLabel != "" {
		fmt.Printf(", label=%s", who.KeyLabel)
	}
	fmt.Printf(")\nSaved configuration to %s\n", cfgPath)
	return nil
}

func cmdWhoAmI() error {
	eff, err := client.LoadEffectiveConfig("")
	if err != nil {
		return err
	}
	hc, err := client.NewHTTPClient(eff.ServerURL, eff.APIKey)
	if err != nil {
		return err
	}
	who, err := hc.WhoAmI()
	if err != nil {
		return err
	}
	fmt.Printf("Server:   %s\nUser:     %s (%s)\nKey ID:   %s\n", eff.ServerURL, who.Username, who.UserID, who.KeyID)
	if who.KeyLabel != "" {
		fmt.Printf("Label:    %s\n", who.KeyLabel)
	}
	if eff.EncryptionKey != "" {
		fmt.Println("E2EE:     enabled (client-side AES-256-GCM)")
	} else {
		fmt.Println("E2EE:     disabled (private server ACLs + local secret redaction active)")
	}
	return nil
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	mode := fs.String("mode", client.PointerModeTrailer, "pointer storage mode: trailer or file")
	syncOnCommit := fs.Bool("sync-on-commit", false, "upload immediately in post-commit instead of waiting for pre-push")
	lookback := fs.Int("lookback-hours", 24, "hours to look back for relevant sessions during commits (-1 for no cutoff)")
	noHooks := fs.Bool("no-hooks", false, "do not install git hooks")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}
	if *mode != client.PointerModeTrailer && *mode != client.PointerModeFile {
		return fmt.Errorf("--mode must be %q or %q", client.PointerModeTrailer, client.PointerModeFile)
	}

	repoRoot, err := gitutil.RepoRoot(".")
	if err != nil {
		return fmt.Errorf("not inside a git repository: %w", err)
	}

	rc := &client.RepoConfig{
		PointerMode:   *mode,
		SyncOnCommit:  *syncOnCommit,
		LookbackHours: *lookback,
		Agents:        []string{"claude", "codex", "antigravity"},
	}
	if err := client.SaveRepoConfig(repoRoot, rc); err != nil {
		return err
	}
	fmt.Printf("Wrote %s (mode=%s, sync_on_commit=%v)\n", client.RepoConfigPath(repoRoot), rc.PointerMode, rc.SyncOnCommit)

	if !*noHooks {
		hooksDir, err := client.InstallHooks(repoRoot)
		if err != nil {
			return err
		}
		fmt.Printf("Installed git hooks in %s (pre-commit, prepare-commit-msg, post-commit, pre-push)\n", hooksDir)
	}
	return nil
}

func cmdHooks(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agsync hooks <install|uninstall|status>")
	}
	repoRoot, err := gitutil.RepoRoot(".")
	if err != nil {
		return err
	}
	switch args[0] {
	case "install":
		dir, err := client.InstallHooks(repoRoot)
		if err != nil {
			return err
		}
		fmt.Printf("Installed agsync git hooks in %s\n", dir)
		return nil
	case "uninstall":
		if err := client.UninstallHooks(repoRoot); err != nil {
			return err
		}
		fmt.Println("Removed agsync git hooks.")
		return nil
	case "status":
		dir, st, err := client.HookStatus(repoRoot)
		if err != nil {
			return err
		}
		fmt.Printf("Hooks directory: %s\n", dir)
		for _, name := range []string{"pre-commit", "prepare-commit-msg", "post-commit", "pre-push"} {
			state := "not installed"
			if st[name] {
				state = "installed"
			}
			fmt.Printf("  %-20s %s\n", name, state)
		}
		return nil
	default:
		return fmt.Errorf("unknown hooks subcommand %q", args[0])
	}
}

func cmdDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	agentFilter := fs.String("agent", "", "filter to a single agent (claude, codex, antigravity)")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	eng, err := client.NewEngine(".", os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	var only []string
	if *agentFilter != "" {
		only = []string{*agentFilter}
	}
	sessions, errs := eng.Discover(only)
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "warning: %v\n", e)
	}
	if len(sessions) == 0 {
		fmt.Printf("No local coding agent sessions found for %s\n", eng.RepoRoot)
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AGENT\tNATIVE_ID\tUPDATED\tFILES\tTITLE")
	for _, s := range sessions {
		title := s.Title
		if title == "" {
			title = "(untitled)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			s.Agent, s.NativeID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), len(s.TouchedFiles), title)
	}
	return tw.Flush()
}

func cmdPush(args []string) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	all := fs.Bool("all", false, "snapshot and push all discovered sessions for this repo regardless of age")
	sessionID := fs.String("session", "", "snapshot and push a specific native session ID")
	agentFilter := fs.String("agent", "", "limit discovery to a specific agent (claude, codex, antigravity)")
	attach := fs.Bool("attach", false, "write opaque pointer files (.agsync/refs/<ref>.json) for pushed sessions")
	visibility := fs.String("visibility", "private", "session visibility: private (default) or shared")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	eng, err := client.NewEngine(".", os.Stdout, os.Stderr)
	if err != nil {
		return err
	}

	var only []string
	if *agentFilter != "" {
		only = []string{*agentFilter}
	}

	var toSnapshot []adapter.Session
	if *all || *sessionID != "" {
		discovered, errs := eng.Discover(only)
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "warning: %v\n", e)
		}
		for _, s := range discovered {
			if *sessionID != "" && s.NativeID != *sessionID && !strings.HasPrefix(s.NativeID, *sessionID) {
				continue
			}
			toSnapshot = append(toSnapshot, s)
		}
		if *sessionID != "" && len(toSnapshot) == 0 {
			return fmt.Errorf("no local session found matching %q in %s", *sessionID, eng.RepoRoot)
		}
	}

	if len(toSnapshot) > 0 {
		head, _ := gitutil.HeadCommit(eng.RepoRoot)
		if *attach {
			eng.Config.PointerMode = client.PointerModeFile
		}
		queued, err := eng.SnapshotSessions(toSnapshot, client.SnapshotOptions{
			Visibility:   *visibility,
			CommitSHA:    head,
			WritePointer: *attach,
		})
		if err != nil {
			return err
		}
		for _, q := range queued {
			fmt.Printf("Queued %s/%s -> %s@%s\n", q.Agent, q.NativeID, q.Ref, q.RevisionID)
		}
	}

	res, err := eng.FlushOutbox(nil)
	if err != nil {
		return err
	}
	if res.Uploaded == 0 && res.Deduplicated == 0 {
		fmt.Println("Nothing to push (all sessions up to date).")
		return nil
	}
	fmt.Printf("Synced %d revision(s) (%d uploaded, %d deduplicated).\n",
		res.Uploaded+res.Deduplicated, res.Uploaded, res.Deduplicated)
	return nil
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	ref := fs.String("ref", "", "pull a specific session ref (or ref@rev) instead of scanning git pointers")
	revRange := fs.String("range", "", "git revision range to scan for commit trailers (default: HEAD history)")
	noRestore := fs.Bool("no-restore", false, "download and cache sessions without hydrating into local agent directories")
	force := fs.Bool("force", false, "overwrite local sessions even if they differ or appear active")
	allRevs := fs.Bool("all-revisions", false, "pull every referenced revision instead of only the latest per session")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	eng, err := client.NewEngine(".", os.Stdout, os.Stderr)
	if err != nil {
		return err
	}

	summary, err := eng.Pull(client.PullOptions{
		ExplicitRef: *ref,
		RevRange:    *revRange,
		Restore:     !*noRestore,
		Force:       *force,
		AllRevs:     *allRevs,
	})
	if err != nil {
		return err
	}

	if summary.PointersFound == 0 {
		fmt.Println("No agsync session pointers found in this repository.")
		return nil
	}
	if summary.Accessible == 0 {
		fmt.Printf("Found %d pointer(s) in repository, but none are accessible with your current API key.\n", summary.PointersFound)
		return nil
	}

	hidden := summary.PointersFound - summary.Accessible
	if hidden > 0 {
		fmt.Printf("Resolved %d of %d pointer(s) (%d private/inaccessible skipped).\n", summary.Accessible, summary.PointersFound, hidden)
	}

	for _, r := range summary.Restored {
		status := "restored"
		if r.Skipped {
			status = "skipped"
		} else if r.Forked {
			status = "forked"
		}
		line := fmt.Sprintf("  [%s] %s/%s -> %s", status, r.Agent, r.NativeID, r.RestoredPath)
		if r.Notes != "" {
			line += " (" + r.Notes + ")"
		}
		fmt.Println(line)
	}
	for _, c := range summary.CachedOnly {
		fmt.Printf("  [cached] %s@%s (%s: %s)\n", c.Ref, c.RevisionID, c.Agent, c.Title)
	}
	return nil
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	remote := fs.Bool("remote", false, "list sessions stored on the central server")
	allRepos := fs.Bool("all-repos", false, "with --remote, list sessions across all repositories")
	agentFilter := fs.String("agent", "", "filter by agent name")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	if *remote {
		repoFP := ""
		repoRoot := ""
		if !*allRepos {
			if r, err := gitutil.RepoRoot("."); err == nil {
				repoRoot = r
				repoFP = gitutil.RepoFingerprint(r)
			}
		}
		eff, err := client.LoadEffectiveConfig(repoRoot)
		if err != nil {
			return err
		}
		hc, err := client.NewHTTPClient(eff.ServerURL, eff.APIKey)
		if err != nil {
			return err
		}
		sessions, err := hc.ListSessions(repoFP, *agentFilter)
		if err != nil {
			return err
		}
		if len(sessions) == 0 {
			fmt.Println("No remote sessions found.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "REF\tREVISION\tAGENT\tVISIBILITY\tOWNER\tUPDATED\tTITLE")
		for _, s := range sessions {
			title := s.Title
			if title == "" {
				title = "(untitled)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				s.Ref, s.RevisionID, s.Agent, s.Visibility, s.OwnerUsername, s.UpdatedAt.Local().Format("2006-01-02 15:04"), title)
		}
		return tw.Flush()
	}

	repoRoot, err := gitutil.RepoRoot(".")
	if err != nil {
		return err
	}
	pointers, err := client.DiscoverRepoPointers(repoRoot, "")
	if err != nil {
		return err
	}
	if len(pointers) == 0 {
		fmt.Println("No session pointers found in this repository.")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "REF\tREVISION\tSOURCE\tCOMMIT")
	for _, p := range pointers {
		commit := p.CommitSHA
		if len(commit) > 10 {
			commit = commit[:10]
		}
		if commit == "" {
			commit = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Ref, p.Revision, p.Source, commit)
	}
	return tw.Flush()
}

func cmdView(args []string) error {
	fs := flag.NewFlagSet("view", flag.ContinueOnError)
	rev := fs.String("rev", "", "specific revision ID (default: latest)")
	limit := fs.Int("limit", 40, "max number of trailing events to display (0 for all)")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: agsync view <ref> [--rev REV] [--limit N]")
	}
	eng, err := client.NewEngine(".", os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	rs, unpacked, err := eng.LoadBundleForView(fs.Arg(0), *rev)
	if err != nil {
		return err
	}
	client.FormatCanonical(os.Stdout, rs, unpacked, *limit)
	return nil
}

func cmdShare(args []string) error {
	fs := flag.NewFlagSet("share", flag.ContinueOnError)
	user := fs.String("user", "", "username on the agsync server to grant access")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *user == "" {
		return fmt.Errorf("usage: agsync share <ref> --user <username>")
	}
	eff, err := client.LoadEffectiveConfig("")
	if err != nil {
		return err
	}
	hc, err := client.NewHTTPClient(eff.ServerURL, eff.APIKey)
	if err != nil {
		return err
	}
	ref, _ := gitutil.ParseTrailerValue(fs.Arg(0))
	res, err := hc.GrantAccess(ref, *user)
	if err != nil {
		return err
	}
	fmt.Printf("Shared %s with %s (visibility=%s, grants=%v)\n", res.Ref, *user, res.Visibility, res.Grants)
	return nil
}

func cmdUnshare(args []string) error {
	fs := flag.NewFlagSet("unshare", flag.ContinueOnError)
	user := fs.String("user", "", "username to revoke access from")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *user == "" {
		return fmt.Errorf("usage: agsync unshare <ref> --user <username>")
	}
	eff, err := client.LoadEffectiveConfig("")
	if err != nil {
		return err
	}
	hc, err := client.NewHTTPClient(eff.ServerURL, eff.APIKey)
	if err != nil {
		return err
	}
	ref, _ := gitutil.ParseTrailerValue(fs.Arg(0))
	res, err := hc.RevokeAccess(ref, *user)
	if err != nil {
		return err
	}
	fmt.Printf("Revoked %s from %s (visibility=%s, grants=%v)\n", *user, res.Ref, res.Visibility, res.Grants)
	return nil
}

func cmdGrants(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: agsync grants <ref>")
	}
	eff, err := client.LoadEffectiveConfig("")
	if err != nil {
		return err
	}
	hc, err := client.NewHTTPClient(eff.ServerURL, eff.APIKey)
	if err != nil {
		return err
	}
	ref, _ := gitutil.ParseTrailerValue(args[0])
	res, err := hc.ListGrants(ref)
	if err != nil {
		return err
	}
	fmt.Printf("Session:    %s\nVisibility: %s\n", res.Ref, res.Visibility)
	if len(res.Grants) == 0 {
		fmt.Println("Grants:     (none — owner only)")
	} else {
		fmt.Printf("Grants:     %s\n", strings.Join(res.Grants, ", "))
	}
	return nil
}

func cmdHookInternal(args []string) error {
	if os.Getenv("AGSYNC_DISABLED") == "1" {
		return nil
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: agsync hook <pre-commit|prepare-commit-msg|post-commit|pre-push>")
	}
	eng, err := client.NewEngine(".", os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	switch args[0] {
	case "pre-commit":
		return eng.RunPreCommit()
	case "prepare-commit-msg":
		if len(args) < 2 {
			return nil
		}
		source := ""
		if len(args) >= 3 {
			source = args[2]
		}
		return eng.RunPrepareCommitMsg(args[1], source)
	case "post-commit":
		return eng.RunPostCommit()
	case "pre-push":
		return eng.RunPrePush(os.Stdin)
	default:
		return fmt.Errorf("unknown hook %q", args[0])
	}
}

// Keep unused time import guard out of trouble if refactored.
var _ = time.RFC3339
