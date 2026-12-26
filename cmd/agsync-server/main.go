package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/agsync/agsync/internal/cliutil"
	"github.com/agsync/agsync/internal/server"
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
		return cmdServe(nil)
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])
	case "user":
		return cmdUser(args[1:])
	case "key":
		return cmdKey(args[1:])
	case "version", "-v", "--version":
		fmt.Printf("agsync-server %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		// Support flags directly like `agsync-server --addr :8080`
		if len(args[0]) > 0 && args[0][0] == '-' {
			return cmdServe(args)
		}
		printUsage()
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func printUsage() {
	fmt.Print(`agsync-server — self-hosted server for syncing coding agent sessions

Usage:
  agsync-server serve [flags]            Start HTTP API server (default command)
  agsync-server user create <username>   Create a user account
  agsync-server user list                List registered users
  agsync-server key create <username>    Generate a new API key for a user
  agsync-server key list [username]      List API keys
  agsync-server key revoke <key-id>      Revoke an API key
  agsync-server version                  Print version

Environment variables:
  AGSYNC_ADDR           Listen address (default ":8080")
  AGSYNC_DATA_DIR       SQLite & blob storage directory (default "./data")
  AGSYNC_MAX_UPLOAD_MB  Max session bundle upload size in MiB (default 100)
`)
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envIntOrDefault(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func openServerStore(dataDir string) (*server.Store, error) {
	return server.OpenStore(filepath.Join(dataDir, "agsync.db"))
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOrDefault("AGSYNC_ADDR", ":8080"), "HTTP listen address")
	dataDir := fs.String("data-dir", envOrDefault("AGSYNC_DATA_DIR", "./data"), "data directory for SQLite DB and blobs")
	maxUploadMB := fs.Int("max-upload-mb", envIntOrDefault("AGSYNC_MAX_UPLOAD_MB", 100), "max bundle upload size in MiB")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	store, err := openServerStore(*dataDir)
	if err != nil {
		return err
	}
	defer store.Close()

	blobs, err := server.NewBlobStore(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		return err
	}

	handler := server.New(store, blobs, server.Config{
		MaxUploadBytes: int64(*maxUploadMB) * 1024 * 1024,
	})

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           requestLogger(handler),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("agsync-server %s listening on %s (data-dir=%s)", version, *addr, *dataDir)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		log.Printf("received %s, shutting down...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(ctx)
	}
}

func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func cmdUser(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agsync-server user <create|list> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("user "+sub, flag.ContinueOnError)
	dataDir := fs.String("data-dir", envOrDefault("AGSYNC_DATA_DIR", "./data"), "data directory")
	if err := cliutil.ParseInterspersed(fs, args[1:]); err != nil {
		return err
	}

	store, err := openServerStore(*dataDir)
	if err != nil {
		return err
	}
	defer store.Close()

	switch sub {
	case "create":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: agsync-server user create [--data-dir DIR] <username>")
		}
		u, err := store.CreateUser(fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Printf("Created user %s (id=%s)\n", u.Username, u.ID)
		return nil
	case "list":
		users, err := store.ListUsers()
		if err != nil {
			return err
		}
		if len(users) == 0 {
			fmt.Println("No users found.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSERNAME\tCREATED")
		for _, u := range users {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", u.ID, u.Username, u.CreatedAt.Format(time.RFC3339))
		}
		return tw.Flush()
	default:
		return fmt.Errorf("unknown user subcommand %q (expected create or list)", sub)
	}
}

func cmdKey(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: agsync-server key <create|list|revoke> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("key "+sub, flag.ContinueOnError)
	dataDir := fs.String("data-dir", envOrDefault("AGSYNC_DATA_DIR", "./data"), "data directory")
	label := fs.String("label", "", "optional label for the API key (e.g. macbook-pro)")
	if err := cliutil.ParseInterspersed(fs, args[1:]); err != nil {
		return err
	}

	store, err := openServerStore(*dataDir)
	if err != nil {
		return err
	}
	defer store.Close()

	switch sub {
	case "create":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: agsync-server key create [--data-dir DIR] [--label NAME] <username>")
		}
		info, rawKey, err := store.CreateAPIKey(fs.Arg(0), *label)
		if err != nil {
			return err
		}
		fmt.Printf("Created API key %s for user %s\n", info.ID, info.Username)
		fmt.Printf("API Key (save now, it will not be shown again):\n%s\n", rawKey)
		return nil
	case "list":
		username := ""
		if fs.NArg() > 0 {
			username = fs.Arg(0)
		}
		keys, err := store.ListAPIKeys(username)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			fmt.Println("No API keys found.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSER\tPREFIX\tLABEL\tSTATUS\tLAST_USED")
		for _, k := range keys {
			status := "active"
			if k.RevokedAt != nil {
				status = "revoked"
			}
			lastUsed := "-"
			if k.LastUsedAt != nil {
				lastUsed = k.LastUsedAt.Format(time.RFC3339)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s...\t%s\t%s\t%s\n", k.ID, k.Username, k.Prefix, k.Label, status, lastUsed)
		}
		return tw.Flush()
	case "revoke":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: agsync-server key revoke [--data-dir DIR] <key-id>")
		}
		if err := store.RevokeAPIKey(fs.Arg(0)); err != nil {
			return err
		}
		fmt.Printf("Revoked API key %s\n", fs.Arg(0))
		return nil
	default:
		return fmt.Errorf("unknown key subcommand %q (expected create, list, or revoke)", sub)
	}
}
