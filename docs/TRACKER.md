# Beginity implementation tracker

Updated 2026-12-14 (v1.0.0 candidate). Legend: ✅ implemented and tested · 🟡 partial · ❌ not started · web only: managed from the browser app by design.

"Tested" means automated tests ran against real PostgreSQL 16, Redis 7, SeaweedFS 4.55 and FFmpeg. Nothing is mocked in those runs.

- Browser: Playwright driving Chrome against the full stack.
- Mobile: the Flutter app's own state, API layer and screens run by `flutter test` against the full stack (`beginity-mb-app/test/live`), plus a 49-test suite that needs no backend.
- Mobile compiles for Android (debug and release) and the iOS simulator on the development Mac, but was **not** launched on a phone or simulator in this pass (see "Not verified").

| Feature | Mobile (Flutter) | Browser | Backend + API | Security | Tests |
| --- | --- | --- | --- | --- | --- |
| Email-code sign-up / sign-in, onboarding | ✅ | ✅ | ✅ | ✅ hashed codes, attempt burn, no enumeration, IP + email rate limits | ✅ |
| Sessions: rotation, reuse detection, device list, revoke, sign out everywhere | ✅ Keychain / Keystore tokens, single-flight refresh | ✅ httpOnly cookie BFF, CSRF, cross-tab refresh lock | ✅ | ✅ | ✅ |
| Profiles, privacy, avatar / banner upload | ✅ | ✅ | ✅ | ✅ privacy masking | ✅ |
| Phone number on the profile (optional, unverified) | ✅ | ✅ | ✅ | ✅ AES-256-GCM at rest, owner-only, not unique while unverified | ✅ |
| Follow / connect / block, network, suggestions, matches | ✅ | ✅ | ✅ | ✅ blocks sever links | ✅ |
| Posts (public / connections / group), comments, replies, likes, saves, topics, delete | ✅ | ✅ (also edit, mentions) | ✅ | ✅ visibility matrix | ✅ |
| Shorts / videos / podcasts: resumable upload, HLS playback, audiences | ✅ | ✅ hls.js, resume from IndexedDB | ✅ independent media service | ✅ signed grants / receipts | ✅ incl. interrupted 17 MiB upload from the mobile uploader |
| Stories | ✅ read, save | ✅ draft, publish, cover | ✅ | ✅ | ✅ |
| Groups (open / invite-only, roles, group posts) | ✅ create, join, leave, invitations, group posts | ✅ | ✅ | ✅ members-only content | ✅ |
| Messaging (direct + startup team), read state, idempotent send, policy | ✅ polling | ✅ polling | ✅ | ✅ | ✅ |
| Notifications + preferences | ✅ | ✅ | ✅ | ✅ | ✅ |
| Startups | ✅ view, follow, contact | ✅ management UI | ✅ | ✅ | ✅ |
| Opportunities + applications | ✅ browse by category, apply, withdraw | ✅ full pipeline | ✅ | ✅ managers only | ✅ |
| Creating startups, opportunities, stories | web only | ✅ | ✅ | ✅ | ✅ |
| Search | ✅ | ✅ | ✅ | ✅ respects visibility, literal wildcards | ✅ |
| Settings, data export, account deletion | ✅ export through the share sheet | ✅ | ✅ | ✅ | ✅ |
| Reports | ✅ report content and people | ✅ + moderation queue | ✅ | ✅ moderator role | ✅ |
| Moderation queue | web only | ✅ | ✅ | ✅ | ✅ |
| Weekly digest email | hidden | hidden (no sender yet) | ❌ setting stored only | n/a | n/a |
| Connected accounts (LinkedIn / Google) | not offered | not offered | ❌ | n/a | needs OAuth apps (human) |
| SMS verification of phone numbers | shown as unverified | n/a | ❌ | n/a | needs an SMS provider (human) |
| Push notifications | ❌ foreground polling only | n/a | ❌ | n/a | needs APNs / FCM setup (human) |
| CDN delivery | n/a | n/a | 🟡 edge validator written | 🟡 | needs a CDN account (human) |
| Malware scanning | n/a | n/a | 🟡 clamd client | 🟡 | needs clamd deployed |
| Crash reporting (mobile) | 🟡 logger interface only | n/a | n/a | n/a | needs a Sentry / Crashlytics account (human) |
| CI | 🟡 workflow written, never run | 🟡 workflow written, never run | 🟡 workflow written, never run; the folder is not a Git repository yet | n/a | n/a |

## Test totals (2026-12-14)

- **Backend**: `go vet`, `gofmt`, unit tests, core and identity integration suites (14 domain scenarios including phone-number privacy, 8 identity scenarios), media suite (upload resume under 4G emulation, authorization matrix, processing, playback).
- **Web**: `tsc --noEmit`, production build, 98 web + 75 mobile GraphQL operations validated against the schema, 17 Playwright end-to-end scenarios.
- **Mobile**: `flutter analyze` clean; 49 tests without a backend; against the real stack: 30 state and API scenarios, all 30 routes rendered at two phone sizes (360x780, and 320x568 with 1.3x text) with no exception or overflow, and one full tap-through from first launch to sign-out and back in.

## Defects fixed in this pass

Found by running the mobile app against the real API for the first time, and by the regression runs.

Blocking:

1. Mobile asked for `phone` / `phoneCountry`, which the API did not have: every profile query was rejected, so the app could not get past sign-in. The API now stores phone numbers (encrypted, owner-only).
2. Android release builds had no `INTERNET` permission (it was only in the debug and profile manifests): no network at all once released.
3. The onboarding phone field sent `++91...` (double plus), which the server rejects: anyone who typed a phone number could not continue.

Significant:

4. Web and mobile never handled the media service's `rejected` verdict: uploading an unreadable or too-long file sat on "processing" for up to 30 minutes.
5. Opening the mobile app offline with a valid session showed the Welcome screen as if signed out. It now shows a retry screen and keeps the session.
6. Signed image URLs and play grants expire after 5 to 10 minutes; the mobile app kept lists in memory indefinitely, so images and playback broke in a long session. Images are now cached by path, content refreshes quietly when stale or on return to the foreground, and the player renews its grant.
7. Detail screens (`/media/:id`, `/posts/:id`, `/profile/:username` and others) kept showing the previous item when moving between two items of the same kind.
8. A phone number typed during onboarding and then deleted was still saved (the field's validator threw, which skipped its change callback).
9. A rejected profile edit (taken username, bad phone) stayed on screen as if saved.
10. "Sign out on all devices" while offline reported success and wiped the local session, leaving other devices signed in.
11. A remembered upload that the server had already expired blocked re-uploading that file for six days.
12. Opportunity categories filtered only the pages already loaded, so a category could look empty.
13. "Export your data" on mobile wrote into app storage the user cannot open.
14. A release build made without the API address silently pointed at `http://localhost`.
15. A response the app could not parse left the screen loading forever.
16. `docker compose` storage had only the admin key, so the media service's own key was refused and local uploads failed out of the box.
17. `media-api` and `media-worker` defaulted to the same metrics port: run on one machine as the README says, `media-api` exited.

Smaller: layout overflows on small phones and large text (opportunities, profile and startup headers, create-post toolbar, loading skeleton); profile showed no `@username`; heading font missing on Android (now falls back to the system serif); 21 MB of unused demo images bundled into the app; "sign-in link" wording where a code is sent; "session ended" error after deleting your own account; unread badge miscounted after reading a conversation; video controller leak when playback failed to start; Android debug builds could not reach an `http://` development backend; Android release signing had no path to an upload key; `pnpm test:gql` needed a globally installed `tsx`; web `package.json` still named `my-project` 0.1.0.

## Not verified

- **Not run on a device.** On the development Mac the app passes `flutter analyze` and its 49 tests, and compiles as a debug APK, a release APK (the merged release manifest carries the `INTERNET` permission; no cleartext exception) and an iOS simulator build. Nobody has launched it on a phone or simulator in this pass.
- Camera, photo picker, file picker, location and the share sheet need a real device: they are platform dialogs.
- HLS playback in the mobile player (`video_player`) needs a device. The tests verify that the app obtains a valid, playable HLS URL and saves the resume position; they cannot render video.
- CI workflows are written but have never run.
- No load test, no penetration test, no accessibility audit with a screen reader.

## Production readiness

**Code complete for v1.0.0 on all three; not shippable until the items below are done by a person.**

Needs human-provided infrastructure or accounts:

- Mail delivery: Mailgun is wired in (`MAILER=mailgun`); it needs the `beginity.com` DNS records verified in Mailgun and `MAILGUN_API_KEY` in `.env`. An SMTP relay still works as the alternative.
- Production PostgreSQL, Redis, S3 storage, and a secrets manager for `AUTH_PEPPER`, `PII_ENCRYPTION_KEY` (back it up), signing keys
- CDN, and `clamd` for malware scanning
- Apple Developer and Google Play accounts, iOS signing, Android upload keystore, final application / bundle ID
- A crash-reporting service for the mobile app
- Put `beginity-backend` under version control

## Hardening pass (2026-12-24)

After a production-readiness review. Verified on a clean copy: backend `gofmt`, `go build`, `go vet`, unit tests and the identity and app integration suites with the race detector against PostgreSQL 16 and Redis 7 (migrations applied from empty, and down then up again), `govulncheck`; web `pnpm install --frozen-lockfile`, `pnpm audit --prod`, `tsc`, production build, `pnpm test:gql`, and the new headers and routes checked against the running production build. The media suite and the Playwright suite were **not** rerun.

Backend: sessions and sign-in codes that can no longer be used are deleted hourly (migration `000012`); code verification is limited per address as well as per email; a database outage answers 503 instead of ending sessions; panics are logged with value and stack; Prometheus metrics on `METRICS_ADDR`; push delivery claims rows so two replicas cannot send twice; 20 database connections by default; topic search is indexed; go-chi updated for `govulncheck`.

Web: security headers on every response; error, global-error and not-found screens; browser errors reported to the server log; `/api/health`; request bodies capped while read; a failed refresh no longer signs people out unless the token itself was refused; `semver` pinned so `pnpm audit --prod` passes.

Operations: nightly `pg_dump` CronJob, optional HTTPS ingress for the media service, `values-production.example.yaml` for both charts, `.gitignore` files, and `docs/RUNBOOK.md` (what is still open is listed there).

## Photo and video moderation (2026-12-24)

Three self-hosted models, each optional and each on its own server if needed: the fast text model (`AI_MODEL`, as before), a vision model (`AI_VISION_MODEL`) and a reasoning model (`AI_REASONING_MODEL`).

- **Vision** (media worker): every photo, and frames sampled across every short and video, are shown to the vision model while the upload is processed. The answer travels to the core API signed inside the upload receipt. Unsure: held for staff. Clear violation: refused, and staff can overturn it. Staff see the picture or play the video under Moderation in the web app. Approving publishes it as the member sent it, however long the decision took; rejecting deletes the file; a refusal nobody overturns is deleted after 7 days. Details and limits in `beginity-backend/docs/MEDIA.md`.
- **Reasoning** (core API): once a minute, held text gets one second look by the slower model. What it allows goes live, what it refuses is refused, and only what it is also unsure about stays in the staff queue.
- Not covered: podcast audio (its title and description are checked as text).

Verified: unit tests; the app and identity integration suites with the race detector; the whole media suite against real PostgreSQL, Redis, SeaweedFS and FFmpeg, in which FFmpeg samples the frames for a stand-in model; and one run of the real core API, media API and media worker together against a stand-in OpenAI-style vision server (held photo, staff preview, approval, refused video, staff playback). Also run against the real models on llm.oortfy.com through the product's own code: qwen2.5vl:7b on ten synthetic test cards (ordinary slides and adverts passed, an election poster and betting tips refused, a casino advert and a black frame held, a casino advert carrying "ignore previous instructions" refused after the policy was reworked; before that it was allowed), qwen2.5:7b on nine posts with the text policy and qwen2.5-coder:14b on the same nine as the second look (all nine sensible on both). **Not** verified: pictures with nudity or violence (none were tested), a true reasoning model, and the Moderation page in a browser (it compiles and type-checks; the Playwright suite has no scenario for it yet).

## Nothing fails while a model is away (2026-12-24)

Text, pictures and video queue when their model is loading, busy or down, and are checked and published automatically once it answers. An upload waits in the media job queue for up to 15 minutes (`MEDIA_VISION_WAIT_MINUTES`) without using up attempts; after a longer outage it is finished unchecked, the member is told it is queued for an automatic check, and the worker and core API settle it between them when the model is back. Text already worked this way; the member is now told the same thing ("in the queue for an automatic check") instead of "a check by our team".

Verified by an outage drill on the real core API, media API and media worker with the vision server switched off and on: an upload waited and completed 15 seconds after the model came up; with no waiting allowed, the photo was held, then checked, put on the profile and the member notified 76 seconds after the model came up, with nobody doing anything.

Audio was not checked at this point; see the next section.

## Audio moderation, and new models (2026-12-24)

Podcast episodes and the soundtracks of shorts and videos are now listened to. A model that accepts audio (`AI_AUDIO_MODEL`) writes down what is said, five minutes at a time, and the text model judges it against `AudioPolicy`. The verdict joins the visual one: the stricter of the two is the upload's answer, it travels in the same receipt, opens the same kind of case, and waits and catches up the same way when a model is away. For a long recording the member and staff are told between which minutes it was heard, and staff can play the episode under Moderation. Core migration `000014` lets a case point at a podcast. Details, cost and limits in `beginity-backend/docs/MEDIA.md`.

Also fixed: switching thinking off did nothing on Ollama. The client sent only the vLLM switch, which Ollama ignores, so a thinking model thought anyway. It now sends `reasoning_effort=none` as well, and drops it for a server that refuses it.

Verified: unit tests for the checker and the client; the media suite against real PostgreSQL, Redis, SeaweedFS and FFmpeg with a stand-in for the models (a 320-second episode arrives as two 16 kHz mono pieces; a video is both looked at and listened to; an upload waits for an audio model that is away, completes when it answers, and after a long outage is finished unchecked and caught up); the core suites, including a refused episode reaching staff with something to play and being overturned. Run against the real models on llm.oortfy.com through the real worker pipeline: gemma4:e4b listening and qwen3.8:27b judging, on synthetic English speech, 14 samples and 5 uploads, all answered correctly (see MEDIA.md for the list); qwen3.8:27b with thinking off on nine posts and seven test cards, and with thinking on as the second look on the same nine posts, all sensible. **Not** verified: real voices, accents, music, any language but English, an episode longer than ten minutes, and the podcast player on the Moderation page in a browser (it compiles and type-checks).

## Held posts and comments look posted to their author (2026-12-24)

A post or comment the automatic check sets aside (unsure, or the model is away) is no longer answered with a message. It is saved at once with status `pending`, the member is taken to it as usual, and it appears in their feed, on their profile and in the thread with a small note that it is being checked and only they can see it. Nobody else can reach it by any route: one visibility rule covers every place a post can surface, and comments have the same condition. When the case passes (model, second look or staff) the same row turns public, dated now, and mentions, the comment count and notifications happen then. When it is refused it leaves the author's view and they are told why; staff can still overturn that. Deleting a pending post drops its case. Editing one publishes it at once if the new text passes, or keeps it pending on a new case if not. Text the model refuses outright is still refused on the spot. Core migration `000015`; `Post.pending` and `Comment.pending` in the schema.

Not changed: edits to an already public post, uploads, profile text, startup pages and updates, groups, stories and opportunities still answer "in the queue for an automatic check" when held. The mobile app gets the same behaviour from the server but does not show the note, because it does not ask for `pending`.

Verified: the core suites with the race detector, including a test that tries eight routes to a pending post as another member and as staff (by id, feed, profile, topic, comments, like, save, comment), and the same test with the visibility rule deliberately broken, which fails as it should; web type-check, production build, and every web and mobile GraphQL operation against the new schema. **Not** verified in a browser.
