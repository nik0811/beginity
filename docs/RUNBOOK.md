# Beginity runbook

For one person running everything. Short on purpose. Updated 2026-12-24.

## 1. Before anything else: put the code under version control

The backend has never been in Git, and most of the web app is uncommitted. Until this is
done, one failed disk loses the product.

```sh
# backend (a .gitignore that keeps .env out is already in place)
cd beginity-backend
git init -b main && git add -A && git commit -m "Beginity backend v1.0.0 candidate"
git remote add origin git@github.com:<you>/beginity-backend.git && git push -u origin main

# web: commit the real app onto main
cd ../beginity-app
git add -A && git commit -m "Beginity web v1.0.0 candidate"
git push
```

`docker-compose.yml`, `.env.example` and `docs/` in this folder belong to no repository.
A `.gitignore` is here so `git init` in this folder is safe too (it skips `.env`,
`.dev-mail` and the three app folders).

Both CI workflows now pass their dependency checks. The first push is the first time
they run, so read the result.

## 2. Going live on your own server

Copy the two example files, adjust hostnames, and install with them:

```sh
cd beginity-backend
cp deploy/helm/beginity-backend/values-production.example.yaml deploy/helm/beginity-backend/values-production.yaml
HELM_VALUES=deploy/helm/beginity-backend/values-production.yaml deploy/helm/install.sh

cd ../beginity-app
cp deploy/helm/beginity-web/values-production.example.yaml deploy/helm/beginity-web/values-production.yaml
VPN_PUBLIC_HOST=app.beginity.com COOKIE_SECURE=true \
HELM_VALUES=deploy/helm/beginity-web/values-production.yaml deploy/helm/install.sh
```

What those files change, and why it matters:

| Setting | Why |
| --- | --- |
| Services become `ClusterIP` | Otherwise the API (8080), media (8090), storage (8333) and web (3000) are also reachable over plain HTTP beside Traefik, and a visitor can send a forged `X-Forwarded-For` to dodge the per-address rate limits. |
| `media.ingress` on, `mediaPublicUrl` https | A browser on an https page refuses to call an http media address, so uploads and playback fail without it. Add `media.beginity.com` to DNS; the certificate script now includes it. |
| `COOKIE_SECURE=true` | The web install script used to force this off. Without it session cookies have no `Secure` flag. |
| `trustedProxyCidrs` | Only the ingress and web pods may report client addresses. Check that Traefik sees real client addresses (on k3s set `externalTrafficPolicy: Local` on the Traefik service). If every visitor appears as one address, the sign-in limit of 30 emails per 15 minutes per address applies to all of them together. |

Tag images with the Git commit instead of the reusable `k3s` tag (`--set image.coreApi.tag=<sha>`).
Rolling back is then `helm rollback beginity-backend` and it really is the old code.

## 3. Backups

What exists: a nightly `pg_dump` (CronJob `beginity-backend-pg-backup`, 21:30 UTC) to the
volume `beginity-backend-backups`, kept for `backups.retentionDays` days. Each dump is
checked for readability before it is kept.

What it does not cover, and only you can fix:

1. **The dumps sit on the same machine as the database.** Copy them elsewhere every
   night. They are ordinary files in the volume's directory on the node
   (`kubectl get pv | grep backups`, then look under `/var/lib/rancher/k3s/storage/`):
   `rsync -a <that directory>/ backup-host:/srv/beginity/pg/`
2. **Uploaded media** (the SeaweedFS volume) is not in the database dump. Copy that
   volume too, or accept that a lost disk loses every photo and video.
3. **`PII_ENCRYPTION_KEY`**. Stored phone numbers cannot be read without it. Keep a copy
   outside the server, with the rest of `.env`, in a password manager.

Take one now and restore it once before real users arrive (I could not test the restore
steps below against your cluster; treat the first run as the test):

```sh
kubectl -n beginity create job --from=cronjob/beginity-backend-pg-backup backup-now
kubectl -n beginity logs job/backup-now

# Restore into a new database, look at it, then swap.
kubectl -n beginity scale deploy beginity-backend-api beginity-backend-media-api beginity-backend-media-worker --replicas=0
kubectl -n beginity exec -i deploy/beginity-backend-postgres -- sh -c \
  'createdb -U "$POSTGRES_USER" beginity_restore && pg_restore -U "$POSTGRES_USER" -d beginity_restore' < beginity-YYYYMMDD-HHMMSS.dump
kubectl -n beginity exec -it deploy/beginity-backend-postgres -- sh -c \
  'psql -U "$POSTGRES_USER" -d postgres -c "ALTER DATABASE beginity RENAME TO beginity_old" -c "ALTER DATABASE beginity_restore RENAME TO beginity"'
kubectl -n beginity scale deploy beginity-backend-api beginity-backend-media-api beginity-backend-media-worker --replicas=1
```

## 4. Knowing something is wrong

Nothing pages you yet. The cheapest useful setup:

- An external uptime monitor on `https://api.beginity.com/health/ready` (database and Redis
  reachable) and `https://app.beginity.com/api/health`.
- Log lines worth an alert, all JSON on stdout:

| Search for | Meaning |
| --- | --- |
| `request panic recovered`, `resolver panic recovered` | A bug. The line carries the panic value and the stack. |
| `client error` (web pod) | Someone saw an error screen in the browser. |
| `session lookup failed` | The API could not reach PostgreSQL. Clients were told to retry, not signed out. |
| `sign-in email failed` | Mailgun refused or was unreachable. Nobody can sign in while this repeats. |
| `could not recheck held content` | The moderation model is down. Posts are being held for you. |
| `visual check failed`, `audio check failed`, `asset waiting` (media worker) | The vision or audio model is not answering. Uploads wait in the queue and finish by themselves when it is back. Worth an alert only if it goes on for more than a few minutes. |
| `second look failed` | The reasoning model is down. Held text simply waits for you, as before. |

- Metrics, if you run Prometheus: set `api.metricsAddr: "0.0.0.0:9092"` and scrape `/metrics`.
  Start with `api_http_requests_total{status=~"5.."}`, `api_panics_total`,
  `api_rate_limited_total`, `api_db_pool_acquired` against `api_db_pool_max`, and the media
  worker's `media_queue_depth` and `media_queue_dead`.

## 5. When it breaks

1. `kubectl -n beginity get pods` and `kubectl -n beginity logs deploy/beginity-backend-api --tail=200`.
2. Nobody can sign in: check `sign-in email failed`, then the Mailgun dashboard, then Redis
   (sign-in refuses to run when the rate limiter cannot be reached).
3. Everything answers 503: PostgreSQL. `kubectl -n beginity logs deploy/beginity-backend-postgres`.
4. Uploads stuck on "processing": `kubectl -n beginity logs deploy/beginity-backend-media-worker`,
   and `media_queue_dead` above zero means jobs gave up.
5. A bad release: `helm -n beginity rollback beginity-backend` (and `beginity-web`).
   Migrations only go forward in production; a rollback keeps the new schema.

## 6. Still open, and not fixable in code

- `beginity-app/lib/legal.ts`: `draft: true` and the operator is not a legal entity. The
  privacy policy and terms say "Draft for review" to every visitor until you change it.
- Mailgun: SPF and DKIM records for beginity.com verified, or sign-in codes land in spam.
- Photo and video moderation is built but off until you set `AI_VISION_MODEL` (and
  `AI_VISION_BASE_URL` if the vision model has its own port) in `.env` and reinstall.
  The same goes for `AI_REASONING_MODEL`, which settles held text before it reaches you.
  Read `VisualPolicy` in `beginity-backend/internal/media/vision.go` once and edit it to
  your rules. Then upload a few real photos and a video and look at what lands under
  Moderation: how strict a given model is can only be seen by trying it.
- The model server at llm.oortfy.com (Ollama) is reachable only inside your network: the
  name resolves to 192.168.110.41 and nothing answers from outside (checked 2026-12-24).
  It asks for no key, so `AI_API_KEY` is ignored there and anything on that network can use
  it. That is a decision, not a fault. It becomes one the day that address is published or
  port-forwarded, so check this line again if the network changes.
- The models on that server, as of 2026-12-24, and the settings that use them:

  ```
  AI_BASE_URL=https://llm.oortfy.com/v1
  AI_MODEL=qwen3.8:27b
  AI_THINKING=off
  AI_TIMEOUT_MS=10000
  AI_VISION_MODEL=qwen3.8:27b
  AI_VISION_THINKING=off
  AI_REASONING_MODEL=qwen3.8:27b
  AI_AUDIO_MODEL=gemma4:e4b
  ```

  One model does text, pictures and the second look, so nothing is swapped in and out;
  gemma4:e4b only listens. Both stay loaded together (17.5 GB and 0.4 GB of GPU memory
  reported by Ollama). `AI_THINKING=off` is not optional: without it qwen3.8 thinks first,
  a post takes seconds instead of half a second, and answers get cut off. Leave
  `AI_REASONING_THINKING` empty, that one is meant to think.
- Leave `OLLAMA_KEEP_ALIVE` at its default. After five idle minutes the model is unloaded
  and the next post waits for it: 5.3 s measured for qwen3.8:27b, which is why
  `AI_TIMEOUT_MS` is 10000 above and not the default 6000. If a load ever takes longer
  nothing fails, the post is queued and checked within a minute.
- Audio moderation is built but off until `AI_AUDIO_MODEL` is in `.env` and the core
  database has migration `000014`. Read `AudioPolicy` in
  `beginity-backend/internal/media/audio.go` once. It has only been tried on synthetic
  English speech: upload a real episode, and one in Hindi, before you rely on it.
- You are the only moderator, but a model being away no longer puts work on you: posts,
  pictures, video and audio queue, and are checked and published automatically once it answers.
- A held post or comment is saved at once and its author sees it as posted, with the note
  "Under review" with the reason it is waiting. Nobody else can reach it until it passes
  (core migration `000015`). The other places still answer with "in the queue for an
  automatic check" instead: edits to a public post, uploads (photos, shorts, videos,
  podcasts, profile photo), profile text, startup pages and updates, groups, stories and
  opportunities.
- If a plain post gets "in the queue for an automatic check" or stays under review for
  more than a minute, the core API is not getting an answer from the model. Search its log
  for `automatic content check failed`; the line carries the reason (wrong address from
  inside the container, timeout, model name). A working model answers a post in under a
  second and only holds what it is unsure about.
  Only what a model is unsure about waits for you.
- The browser end-to-end suite (Playwright) was last run on 2026-12-14, before the
  moderation, staff, phone and push changes, and has no scenario yet for a held picture.
  Run it once before launch. The backend suites, including the full media suite against
  real storage and FFmpeg, were rerun on 2026-12-24.
- Not done at all: load test, penetration test.
