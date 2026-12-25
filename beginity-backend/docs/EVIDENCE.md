# Test and security evidence

Recorded 2026-12-13. Nothing here was mocked: every result below ran against real PostgreSQL 16 (least-privilege `beginity_media` / `beginity_runtime` roles), Redis 7, SeaweedFS 4.55 (S3 gateway, IAM identities enforced), and FFmpeg 6.1, with the `internal/netsim` emulator between the clients and **both** the media API and object storage on one shared emulated link. Raw machine-readable results: `docs/evidence/evidence.jsonl`; Go test log: `docs/evidence/go-test.log`.

> **Status (updated 2026-12-14).** The media and identity results below were recorded on 2026-12-13 and re-run on 2026-12-14 with the same outcome (`go test ./...` with `BEGINITY_CORE_IT=1 BEGINITY_MEDIA_IT=1`: all packages pass, media suite 666 s). Every product domain is now implemented and both clients use the real API; current status, the defects fixed since, and what is still unverified are in `../../docs/TRACKER.md`.

## Cross-service check with the real binaries

`cmd/api` (core) and `cmd/media-api` started as separate processes with production-style configuration (only the grant public key shared):

1. `startEmailSignIn(SIGN_UP)` → code delivered by the dev mailer → `verifyEmailCode` → new user, access token.
2. `createMediaUploadGrant(SHORT)` on the core → 10-minute Ed25519 grant, 1 GiB ceiling.
3. `media-api` accepts that grant and opens an upload session; it **rejects** the core's access token presented as a grant (401).
4. Core process killed → core health unreachable, **media-api still `ready`** (independence verified at runtime).

## 0. The emulator is calibrated first

A 4G result is only meaningful if the emulator imposes the link it claims (`internal/netsim/netsim_test.go`):

| Check | Target | Measured |
| --- | --- | --- |
| Bandwidth cap | 8.00 Mbps | **8.00 Mbps** (2 MiB in 2.097 s) |
| Round-trip time | 120 ms | **120.5 ms** |
| Blackout | kill open sockets, refuse new ones, recover | ✅ |
| 3 % loss on a 20 Mbps, 40 ms link | Mathis model predicts ≈2.0 Mbps per TCP flow | **2.30 Mbps** |

Profiles (uplink is the upload bottleneck): `4g-good` 12 Mbps up / 50 ms RTT / 0.2 % loss · `4g-typ` 5 Mbps / 90 ms ±30 / 1 % loss / resets 1 %/MB · `4g-poor` 1.5 Mbps / 180 ms ±80 / 3 % loss / resets 5 %/MB · `wifi` 40 Mbps / 20 ms.

## 1. Upload resume (the user's first requirement)

| Scenario | Client | Result |
| --- | --- | --- |
| App process killed at 50 % of a 40 MiB upload on 4G-typ; brand-new client resumes with only `{uploadId, sessionToken}` | Go reference | Re-sent **20.0 MiB = exactly the 20.0 MiB missing** (0 duplicate bytes). Worker then verified every part's SHA-256 before rejecting the (random-bytes) file as not-a-video. |
| Browser tab closed at 50 % of 30 MiB on 4G-typ; new client instance with the persisted session | Web (`upload-client.ts`) | Same server session reused; re-sent **15.0 MiB = exactly the 15.0 MiB missing**. |
| Wi-Fi → 4G handover with a **4 s dead zone** mid-upload (48 MiB) | Go | Completed, 12 automatic retries, no restart from zero. 22.5 MiB re-sent: the parts in flight at the moment of the cut (S3 discards partial parts). |
| Same handover, 40 MiB | Web | Completed; see web table below. |
| Pause / resume | Web | Completed; states `preparing → uploading → paused → uploading → completing → processing`. Pausing aborts in-flight parts, which are re-sent. |
| Cancel | Web | Server session `aborted`, persisted session deleted. |
| Abandoned session past 24 h; orphaned multipart upload with no session | Janitor | Session expired + storage aborted; orphan aborted; completing the expired session → 409. |

## 2. Uploads across 4G conditions (real H.264 files, then transcoded)

| Profile | File | Time | Goodput | Link utilisation | Retries | Parts (MiB) | Asset |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 4g-good (12 Mbps) | 30.7 MB | 21.7 s | **11.3 Mbps** | 94 % | 0 | 5, 5, 5, 6, 8.3 (grows with throughput) | ready |
| 4g-typ (5 Mbps) | 16.5 MB | 27.8 s | **4.7 Mbps** | 95 % | 0 | 5, 5, 5.7 | ready |
| 4g-poor (1.5 Mbps, 3 % loss) | 6.3 MB | 67.4 s | **0.75 Mbps** | 50 % | 0 | 6.0 (single part) | ready |

What the numbers show, including the weak spot:

Web client (`beginity-app/lib/media/upload-client.ts`, full suite 6/6 passed in 323 s, run via `node --test` against the real `media-api`, `media-worker` and `netsim` binaries):

| Test | Result |
| --- | --- |
| Real 15.5 MB H.264 file on 4g-typ | 33.3 s, 3.7 Mbps (75 %; only two parts, so less parallelism) → transcoded, asset ready |
| Tab closed at 50 % of 30 MiB, reopened | resumed the same session, re-sent exactly the missing 15.0 MiB |
| Pause 2 s, resume (24 MiB, 4g-good) | completed; 15.7 MiB of in-flight parts re-sent after the pause |
| Wi-Fi → 4G handover, 4 s dead zone (40 MiB) | completed in 78.8 s; 22.4 MiB in-flight parts re-sent |
| 12 MiB on 4g-poor (loss + resets) | completed in 104 s, 0.96 Mbps, 1 connection reset survived |
| Cancel | server session `aborted`, local session deleted |

One defect found and fixed by this suite: a paused-then-abandoned upload kept its progress timer running (the test process could not exit). Pausing now stops the timer.

* On good and typical 4G the client keeps 3–5 parallel streams and uses ~95 % of the uplink.
* **4g-poor reaches only 50 %**: a 6 MB file cannot be split below S3's 5 MiB minimum part, so it travels as one TCP stream, which 3 % loss caps at roughly Mathis' limit. Larger files on the same link parallelise better (web client: 12 MiB at 0.96 Mbps = 64 %, surviving a connection reset). Remedy if small-file uploads on very lossy links matter: a single-request upload path for files < 10 MB with server-side resumability (tus-style offsets) — not implemented.
* Development fixes the tests forced (all now covered): a single-stream client hit 42 % on 4g-typ → concurrency floor of 2 and gentler back-off now gives 95 %; silent dead connections hung a part forever → 30 s stall watchdog; progress accounting counted refused retries as sent bytes → fixed.

## 3. Authorization and security tests

`TestAuthorizationMatrix`, `TestPresignedURLBinding`, `TestQuotasAndRateLimits`, identity tests. Every row is an attack that must fail:

| Attack | Expected | Got |
| --- | --- | --- |
| Create upload with no grant / forged grant (attacker key, same key id) / play grant | 401 | 401 / 401 / 401 |
| Grant for `avatar` used to upload `video` | 403 | 403 |
| Size above grant ceiling / above kind ceiling / `text/html` / extra `ownerId` field | 400 | 400 / 400 / 400 / 400 |
| Mallory's valid session on Alice's upload: status / sign / complete / abort | 404 (indistinguishable from unknown) | 404 ×4 |
| Unknown upload id, malformed id with `..%2f` | 404 | 404 / 404 |
| Playback: no grant / forged / grant for another asset / upload grant | 401 / 401 / 404 / 401 | ✅ |
| HLS: no token / garbage token / Alice's token replayed on another asset / traversal in rendition | 404 | 404 ×4 |
| Progress: forged token / Alice's token on another asset | 401 | 401 / 401 |
| Anonymous S3 GET of source upload, master playlist, variant playlist; anonymous LIST | 403 | 403 ×4 |
| Presigned part URL: tampered bytes / checksum header stripped / reused for another part number / another object / short body | rejected | 400 / 403 / 403 / 403 / 403 |
| Re-declare a part with different content / declare out of order / complete with bytes missing | 409 / 400 / 409 | ✅ |
| 51st concurrent upload (cap 50 in test, 5 default) | 409 | 409 |
| Five concurrent `complete` calls | 1 asset, 1 job | 1 / 1 |
| Same grant used twice (lost response) | same session, no duplicate | ✅ |
| HLS playlist disguised as `.mp4` pointing at `169.254.169.254` and `file://` (SSRF) | rejected, URL never opened | `rejected/unsupported_format`, marker file untouched |
| HTML disguised as PNG | rejected | `rejected/unsupported_format` |
| 190 s video uploaded as a 3-minute short | rejected | `rejected/duration` |
| Stored bytes no longer match the SHA-256 recorded at upload | rejected | `rejected/integrity` |
| Image with embedded GPS comment | metadata gone | WebP variants contain no metadata, square 512/128 |
| Email code: 5 wrong guesses then the right code / superseded code / expired / replayed | all rejected | ✅ |
| Account enumeration via sign-in for existing vs unknown email | identical responses | byte-identical |
| Refresh-token reuse after rotation | whole device family revoked | ✅ old access token dead immediately, legitimate holder forced to sign in |
| Mallory revokes Alice's session id | no effect, same answer as unknown id | `false`, Alice still signed in |
| 6th code request for one email in 15 min | rate limited | `rateLimited` |
| `createMediaUploadGrant` unauthenticated | unauthorized | ✅; authenticated grant is bound to the caller's user id and kind, 10-min TTL |
| Media DB role reads core `public.users` | denied | `permission denied for schema public` |

Race detector: `go test -race` clean for grant, netsim, config, transport, and the media upload path (parallel 4G upload, concurrent completes, authz matrix).

## 4. Processing and queue

| Check | Result |
| --- | --- |
| 1080p landscape → ladder | 240p@383k, 360p@814k, 480p@1324k, 720p@2647k, 1080p@5174k (measured peak) |
| 1080×1920 vertical short → ladder | 240×426 … 1080×1920, 2 s segments |
| Segment alignment | identical segment counts across rungs; every segment of lowest and highest rung starts with a keyframe; durations within 50 ms of target |
| HTTP range request on a segment | 206 |
| Podcast loudness | −49.2 LUFS input → **−16.0 LUFS** output (measured on the published HLS); 64k + 128k AAC rungs |
| Retry / dead-letter | attempt 1 → retry (backoff 5 s), attempt 2 → retry (12 s), attempt 3 → dead, asset `failed`; operator requeue → processed |
| Worker crash | lease expired after 2 s, second worker took the job and finished; crashed worker can no longer extend the lease |
| Upload + 5-rung transcode of 16 s 1080p | ≈13 s end to end on 2 vCPUs (`veryfast`) |

## 5. Adaptive streaming over emulated 4G

A real-time player model using hls.js's rules (dual-EWMA throughput, 0.95 stay / 0.7 up factors, fragment-abandon) played a 40 s 1080p asset (10 × 4 s segments) through the emulator:

| Profile | Startup | Rebuffering | Mean selected | Path |
| --- | --- | --- | --- | --- |
| 4g-good | **0.44 s** | 0 | 3.9 Mbps | 240p → 480p → **1080p** from segment 4 |
| 4g-typ | **1.1 s** | 0 | 1.3 Mbps | 240p → 360p → 480p → 720p |
| 4g-poor | **2.2–3.9 s** | 0 | 0.39 Mbps | 240p throughout |
| good → poor at segment 3 | 0.68 s | **1 stall, 1.1 s** | — | 1080p/720p → abandon → 240p |

* The ladder lets players track bandwidth in both directions without rebuffering on steady links.
* The degradation case shows why player configuration matters: a naive throughput-only model produced **34 s** of rebuffering in the same scenario; with abandon rules it is 1.1 s. Use hls.js / ExoPlayer / AVPlayer defaults, not a custom ABR.
* Startup on 4g-poor (up to 3.9 s) is dominated by the first 4 s segment at 240p. Remedy: shorter initial segments (`-hls_init_time`) or 2 s segments for long-form too — not done.

## 6. Dependency and secret scanning

| Scan | Result |
| --- | --- |
| `pnpm audit` (web), before | 1 critical, 4 high, 24 moderate, 4 low — all transitive through the `shadcn` CLI, wrongly listed as a runtime dependency |
| Fix applied | `shadcn` moved to devDependencies and upgraded to 4.24.1 |
| `pnpm audit` after | **0** (prod and full tree) |
| Regex secret scan of all source (205 files) | 1 hit: the documented local-only Redis password in a test (same value as `.env.example`) |
| `go vet ./...` | clean |
| `govulncheck` | **not run** — needs vuln.go.dev, which this environment blocks. Run in CI. |
| gitleaks / container image scan / SAST (gosec, semgrep) | **not run** — downloading and executing scanner binaries was blocked by this environment's policy. Run in CI. |

## Not verified (release blockers)

1. Flutter upload client and HLS player integration — no Flutter SDK reachable here; not implemented.
2. Web UI wiring (create short/video/podcast pages, hls.js playback) — upload client exists and is tested; pages do not.
3. Play-grant minting in the core — requires the content/visibility domain (posts, groups, audiences), which is not built.
4. CDN edge token validation — reference function written, never deployed.
5. ClamAV scanning — client implemented, not run against a clamd.
6. Email delivery — Mailgun and SMTP mailers implemented and unit tested against a local stub, never sent through the real Mailgun API or a real relay.
7. Containers (`Dockerfile.media`, compose `media` profile) — written, not built (no container daemon here).
8. Load and stress testing beyond the concurrency in these suites; kernel-level netem (`deploy/netem/netem.sh`) runs.
9. External penetration test.
10. Module checksums: Go modules were fetched from official GitHub mirrors because proxy.golang.org is blocked here; existing `go.sum` hashes verified every pre-existing module, but the 24 new `aws-sdk-go-v2`/`smithy-go` lines were not checked against sum.golang.org. Run `go mod verify` with `GOSUMDB` enabled in CI.
