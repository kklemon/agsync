# Self-Hosting `agsync-server` & API Reference

`agsync-server` is a single static Go binary backed by a local SQLite database and disk blob store, authenticated with a fixed API key configured via environment variable.

## Running with Docker Compose

Pull the pre-built multi-arch image (`linux/amd64`, `linux/arm64`) from GHCR (or build locally with `--build`):

```bash
export AGSYNC_API_KEY="$(openssl rand -hex 32)"
docker compose up -d

# Or place AGSYNC_API_KEY=... in a local .env file and run:
# docker compose up -d
# To track the latest master build:
# AGSYNC_IMAGE_TAG=edge docker compose up -d
```

Pre-built images are published to `ghcr.io/kklemon/agsync-server` on every push to `master` (`:edge`, `:master`, `:sha-<commit>`) and on version tags `v*` (`:vX.Y.Z`, `:X.Y`, `:latest`). Cross-platform `agsync` and `agsync-server` archives are attached to GitHub Releases on every `v*` tag.

The default `docker-compose.yml` listens on port `8080` and persists SQLite and blobs in the `agsync_data` Docker volume (`/data`).

## Running Standalone

```bash
make build-server
AGSYNC_API_KEY="$(openssl rand -hex 32)" ./bin/agsync-server --addr 127.0.0.1:8080 --data-dir ./data
```

### Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `AGSYNC_API_KEY` | *(required)* | Fixed Bearer API key required for all `/v1/*` requests |
| `AGSYNC_ADDR` | `:8080` | HTTP listen address |
| `AGSYNC_DATA_DIR` | `./data` | Directory containing `agsync.db` and `blobs/` |
| `AGSYNC_MAX_UPLOAD_MB` | `100` | Maximum bundle upload size in MiB |

## Production Notes

- **TLS**: Run `agsync-server` behind a reverse proxy with HTTPS (Caddy, Traefik, nginx, or Tailscale Serve) so your Bearer API key is always encrypted in transit.
- **Backups**: Back up both `$DATA_DIR/agsync.db` (using `sqlite3 agsync.db ".backup backup.db"`) and `$DATA_DIR/blobs/`. Blobs are immutable and content-addressed, so incremental rsync/restic backups are fast.

## HTTP API Reference

All `/v1/*` endpoints require `Authorization: Bearer <AGSYNC_API_KEY>`.

| Method & Path | Description |
| :--- | :--- |
| `GET /healthz` | Unauthenticated liveness probe (`{"status":"ok"}`) |
| `GET /v1/whoami` | Verifies API key (`{"authenticated":true,"version":"..."}`) |
| `POST /v1/sessions/{ref}/revisions/{rev}` | Registers revision metadata; returns `{upload_required: bool}` |
| `PUT /v1/sessions/{ref}/revisions/{rev}/blob` | Streams binary bundle; server verifies size & SHA-256 |
| `POST /v1/sessions/resolve` | Resolves a batch of `{ref, revision}` queries stored on the server |
| `GET /v1/sessions?repo=&agent=` | Lists latest revision of stored sessions (optional filters) |
| `GET /v1/sessions/{ref}/revisions/{rev}/blob` | Downloads blob (`rev` may be `latest`) |
