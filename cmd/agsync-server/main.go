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
	"time"

	"github.com/agsync/agsync/internal/cliutil"
	"github.com/agsync/agsync/internal/server"
)

var version = "0.2.0-dev"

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
	case "version", "-v", "--version":
		fmt.Printf("agsync-server %s\n", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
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
  agsync-server [serve] [flags]   Start HTTP API server (default command)
  agsync-server version           Print version

Environment variables:
  AGSYNC_API_KEY        Required API key for authenticating clients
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

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOrDefault("AGSYNC_ADDR", ":8080"), "HTTP listen address")
	dataDir := fs.String("data-dir", envOrDefault("AGSYNC_DATA_DIR", "./data"), "data directory for SQLite DB and blobs")
	apiKey := fs.String("api-key", os.Getenv("AGSYNC_API_KEY"), "required fixed API key for authenticating requests")
	maxUploadMB := fs.Int("max-upload-mb", envIntOrDefault("AGSYNC_MAX_UPLOAD_MB", 100), "max bundle upload size in MiB")
	if err := cliutil.ParseInterspersed(fs, args); err != nil {
		return err
	}

	store, err := server.OpenStore(filepath.Join(*dataDir, "agsync.db"))
	if err != nil {
		return err
	}
	defer store.Close()

	blobs, err := server.NewBlobStore(filepath.Join(*dataDir, "blobs"))
	if err != nil {
		return err
	}

	handler, err := server.New(store, blobs, server.Config{
		APIKey:         *apiKey,
		Version:        version,
		MaxUploadBytes: int64(*maxUploadMB) * 1024 * 1024,
	})
	if err != nil {
		return err
	}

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
