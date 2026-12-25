# Beginity backend

Go 1.27.5 GraphQL backend in the separate `beginity-backend/` folder, beside `beginity-app/` (Next.js) and `beginity-mb-app/` (Flutter). Both apps are API clients; neither should connect directly to PostgreSQL, Redis, or object storage.

Read [PLAN.md](PLAN.md) before adding a resolver or data table. It contains the product map, security controls, delivery sequence, SeaweedFS storage decision, and launch gates.

## Current implementation status

Every product domain is implemented behind the GraphQL API and covered by
integration tests against real PostgreSQL, Redis, S3-compatible storage and
FFmpeg (`docs/EVIDENCE.md`, `../docs/TRACKER.md`). Both clients use it: the web
app through its backend-for-frontend, the mobile app directly with bearer tokens.

- **Identity** (`internal/identity`): passwordless email codes (hashed, 10-minute, single-use, 5-attempt burn, newest-only), no account enumeration, rotating refresh sessions with stolen-token reuse detection, device list, revoke one, sign out everywhere, per-email and per-IP rate limits.
- **Product domains** (`internal/app`): profiles and onboarding, follow / connect / block, posts, comments, likes, saves, topics, media publishing with audiences, stories, groups, messaging, notifications, startups, opportunities and applications, search, matches, settings, data export, account deletion, reports and moderation. Visibility is decided once, in shared SQL predicates, for reads, writes, notifications and search.
- **Phone numbers** (`internal/app/phone.go`): optional, encrypted at rest with AES-256-GCM under `PII_ENCRYPTION_KEY`, bound to the owning account, returned only to their owner, included in the data export. Not verified (no SMS provider), so they are not unique.
- **Independent media service** (`cmd/media-api`, `cmd/media-worker`, `cmd/media-migrate`, `internal/media`): resumable direct-to-storage multipart uploads, FFmpeg HLS ladder, podcast loudness normalisation, image sanitisation, durable queue with dead-lettering, janitor, signed playback. Own schema and database role. See [docs/MEDIA.md](docs/MEDIA.md).
- **Four model roles, each optional** (`internal/ai`, all on servers you host; one model can fill several): the fast text model (`AI_MODEL`) checks public text while the member waits; the vision model (`AI_VISION_MODEL`, used by the media worker) looks at every photo and at frames from every video, and the audio model (`AI_AUDIO_MODEL`, also the worker) writes down what is said in every podcast and soundtrack for the text model to judge, see [docs/MEDIA.md](docs/MEDIA.md); the reasoning model (`AI_REASONING_MODEL`) takes a second look, once a minute, at text the fast model was unsure about, so only real judgement calls reach staff. Each role can have its own server (`AI_<ROLE>_BASE_URL`).
- **Housekeeping and visibility** (`cmd/api`): an hourly clean-up deletes expired sign-in codes and sessions that can no longer be used (`identity.Reap`; retired sessions are kept 7 days so a replayed refresh token is still recognised). Prometheus metrics are served on a separate listener (`METRICS_ADDR`, default `127.0.0.1:9092`): request counts and latency by route and status, rate-limit refusals, recovered panics, database pool use. Panics are logged with their value and stack; a database outage answers 503 instead of signing clients out.
- **Transport** (`internal/transport`): POST-only GraphQL, query-complexity and parser-token ceilings, 1 MiB body limit, strict origin allowlist, timeouts, security headers, panic recovery, redacted request logging, live and readiness endpoints.
- **Mobile network emulator** (`internal/netsim`, `cmd/netsim`) used by the upload evidence suites.

Not provided by this repository, needed for production: a Mailgun account (or an SMTP relay), a CDN,
a `clamd` malware scanner, production PostgreSQL / Redis / S3, and secrets
management. Configuration fails closed: missing secrets or insecure production
settings stop the process at startup.

## Local development

1. Copy `.env.example` to `.env`. Its credentials are disposable local-only values; replace them before use and never use them in a deployed environment. Fill in the empty secrets:

   ```sh
   head -c 32 /dev/urandom | base64      # AUTH_PEPPER, PII_ENCRYPTION_KEY (two different values), MEDIA_SESSION_KEY, MEDIA_PLAYBACK_KEY
   ```

   and the two Ed25519 key pairs (grant and receipt) as described in `.env.example`. `PII_ENCRYPTION_KEY` encrypts phone numbers at rest: back it up, because stored numbers cannot be read without it.
2. Start dependencies from this directory:

   ```sh
   docker compose --env-file .env -f deploy/compose.yaml up -d
   ```

3. Run the migration with the local migration/admin role only:

   ```sh
   set -a
   . ./.env
   set +a
   go run ./cmd/migrate up
   ```

4. Run the API with the restricted runtime database role:

   ```sh
   set -a
   . ./.env
   set +a
   go run ./cmd/api
   ```

5. Check `GET http://localhost:8080/health/live`, `GET /health/ready`, or POST `{"query":"{ health }"}` to `/graphql`.

Do not expose local database, Redis, or object-storage ports beyond loopback. Do not use the compose file as a production deployment. Production needs private networking, managed secrets, verified TLS, pinned image digests, backup/restore procedures, and an appropriate multi-node storage topology.

## Object storage

The selected open-source server is [SeaweedFS](https://github.com/seaweedfs/seaweedfs), using its S3-compatible gateway. `docker compose` runs the official `chrislusf/seaweedfs:4.55` image for local development, stores data in a named volume, and publishes only S3 on loopback. Storage credentials stay server-side: clients only ever receive short-lived presigned URLs for one part of one upload, or signed playback URLs. For production, use TLS, private networking, managed credentials, least-privilege IAM (the media service identity may only read, write and list the media bucket), a verified image digest, and a multi-node topology with tested recovery.

## Media service (local)

```sh
go run ./cmd/media-migrate up            # MEDIA_MIGRATION_DATABASE_URL
go run ./cmd/media-api                   # control plane on :8090, metrics on 127.0.0.1:9090
go run ./cmd/media-worker                # FFmpeg workers + janitor (needs ffmpeg/ffprobe on PATH), metrics on 127.0.0.1:9091
```

SeaweedFS must define a least-privilege identity for the media service (Read/Write/List on the media bucket only), separate from its admin identity. The local compose file mounts `deploy/seaweedfs-s3.local.json`, which defines both with the local-only keys from `.env.example`; `deploy/seaweedfs-s3.example.json` is the template for other environments. In production the bucket also needs the CORS rules in `deploy/s3-cors.json` for browser uploads.

## Integration and network-emulation tests

```sh
# PostgreSQL (core and media migrations applied), Redis, SeaweedFS and FFmpeg running locally.
# Stop any separately running media-worker first: it shares the job queue with the media suite.
BEGINITY_CORE_IT=1  go test ./internal/identity/ ./internal/app/ -v
BEGINITY_MEDIA_IT=1 go test ./internal/media/ -v -timeout 30m      # ~10 min: real uploads over emulated 4G
BEGINITY_EVIDENCE_FILE=evidence.jsonl ...                          # machine-readable results
# Web client against the real stack (from ../beginity-app):
BEGINITY_MEDIA_IT=1 BEGINITY_BIN=<dir with media-api, media-worker, netsim> node --experimental-strip-types --test tests/media/upload-client.e2e.test.ts
```

## Commands

```sh
gofmt -w ./cmd ./graph ./internal
go test ./...
go vet ./...
```

Run vulnerability analysis in CI with `govulncheck ./...`; scan container images and deployment manifests before release. Security verification is a release gate, not a claim that software can be proven vulnerability-free.
