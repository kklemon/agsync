# Self-Hosting `agsync-server` & API Reference

`agsync-server` is a single static Go binary backed by a local SQLite database and disk blob store.

## Running with Docker Compose

Pull the pre-built multi-arch image (`linux/amd64`, `linux/arm64`) from GHCR (or build locally with `--build`):

```bash
docker compose up -d
# Or track the latest master build:
# AGSYNC_IMAGE_TAG=edge docker compose up -d
```

Pre-built images are published to `ghcr.io/kklemon/agsync-server` on every push to `master` (`:edge`, `:master`, `:sha-<commit>`) and on version tags `v*` (`:vX.Y.Z`, `:X.Y`, `:latest`). Cross-platform `agsync` and `agsync-server` archives are attached to GitHub Releases on every `v*` tag.

The default `docker-compose.yml` listens on port `8080` and persists SQLite and blobs in the `agsync_data` Docker volume (`/data`).

### Managing Users & API Keys

Admin subcommands talk directly to the SQLite database (WAL mode), so you can run them while the server is live:

```bash
# Create a user
docker compose exec agsync-server agsync-server user create alice

# Create an API key (raw key is shown once — only its SHA-256 hash is stored)
docker compose exec agsync-server agsync-server key create alice --label macbook

# List users / keys
docker compose exec agsync-server agsync-server user list
docker compose exec agsync-server agsync-server key list alice

# Revoke a compromised key immediately
docker compose exec agsync-server agsync-server key revoke key_...
```

## Running Standalone

```bash
make build-server
./bin/agsync-server user create alice --data-dir ./data
./bin/agsync-server key create alice --label dev --data-dir ./data
./bin/agsync-server serve --addr 127.0.0.1:8080 --data-dir ./data
```

### Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `AGSYNC_ADDR` | `:8080` | HTTP listen address |
| `AGSYNC_DATA_DIR` | `./data` | Directory containing `agsync.db` and `blobs/` |
| `AGSYNC_MAX_UPLOAD_MB` | `100` | Maximum bundle upload size in MiB |

## Production Notes

- **TLS**: Run `agsync-server` behind a reverse proxy with HTTPS (Caddy, Traefik, nginx, or Tailscale Serve) so Bearer API keys are always encrypted in transit.
- **Backups**: Back up both `$DATA_DIR/agsync.db` (using `sqlite3 agsync.db ".backup backup.db"`) and `$DATA_DIR/blobs/`. Blobs are immutable and content-addressed, so incremental rsync/restic backups are fast.

## HTTP API Reference

All `/v1/*` endpoints require `Authorization: Bearer <api-key>`.

| Method & Path | Description |
| :--- | :--- |
| `GET /healthz` | Unauthenticated liveness probe (`{"status":"ok"}`) |
| `GET /v1/whoami` | Returns authenticated `{user_id, username, key_id, key_label}` |
| `POST /v1/sessions/{ref}/revisions/{rev}` | Registers revision metadata; returns `{upload_required: bool}` |
| `PUT /v1/sessions/{ref}/revisions/{rev}/blob` | Streams binary bundle; server verifies size & SHA-256 |
| `POST /v1/sessions/resolve` | Resolves a batch of `{ref, revision}` queries; omits unauthorized/missing refs |
| `GET /v1/sessions?repo=&agent=` | Lists latest revision of sessions owned by or shared with the caller |
| `GET /v1/sessions/{ref}/revisions/{rev}/blob` | Downloads blob (`rev` may be `latest`); returns `404` if unauthorized |
| `GET /v1/sessions/{ref}/grants` | Owner-only: lists visibility and granted usernames |
| `POST /v1/sessions/{ref}/grants` | Owner-only: grants `{"username": "..."}` access |
| `DELETE /v1/sessions/{ref}/grants/{username}` | Owner-only: revokes a user's access |
