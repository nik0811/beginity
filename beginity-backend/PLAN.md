# Beginity Backend Plan

## Goal and boundaries

Build one independently deployable Go backend in `beginity/beginity-backend/`, beside the Next.js and Flutter apps. The apps remain clients; neither owns business rules or database access. Both call the same GraphQL API. Start as a modular monolith so authorization, transactions, and privacy rules stay in one place while the product and traffic are still evolving.

## Decisions

| Concern | Decision | Reason |
| --- | --- | --- |
| API | GraphQL over HTTPS, schema-first with `gqlgen` | One typed contract for web and Flutter, with pagination and typed mutations. |
| System of record | PostgreSQL | Relational constraints and transactions fit identities, social relationships, content permissions, groups, and messaging. |
| Cache and transient coordination | Redis | Rate-limit counters, short-lived challenges, and background-job coordination only. PostgreSQL remains authoritative. |
| Object storage | SeaweedFS S3 gateway for local development; AWS S3 API-compatible adapter in the application | Store media bytes outside PostgreSQL; keep ownership, visibility, checksums, and object keys in PostgreSQL. |
| Deployment unit | Go modular monolith | Avoid premature service-to-service trust boundaries and distributed transactions. |
| Database access | `pgx` with explicit SQL and versioned migrations | Keep queries reviewable and avoid runtime query construction from client input. |

**Object-storage decision:** Use [SeaweedFS](https://github.com/seaweedfs/seaweedfs) as the open-source, self-hostable S3-compatible server. It is Apache-2.0 licensed and has active releases; its official docs describe the S3 gateway and `weed mini` single-node mode. Keep the Go application behind an S3 interface so that business logic does not depend on SeaweedFS-specific APIs. Local Compose uses the official `chrislusf/seaweedfs` image on a pinned version tag, with its S3 endpoint published only on loopback. Production must use private networking, TLS, managed secrets, least-privilege S3 identities, a pinned and verified image digest, tested backups/restore, and an appropriate multi-node topology for availability. A local single-node instance is not the production high-availability design. [Official SeaweedFS releases](https://github.com/seaweedfs/seaweedfs/releases) · [Official S3 and Docker docs](https://github.com/seaweedfs/seaweedfs/blob/master/README.md)

## Product domains

1. Identity and sessions: email magic-link sign-in, phone verification, session rotation/revocation, profile onboarding.
2. Profiles and network: profiles, follows, connection requests, followers/following lists, search, matches.
3. Community content: posts, comments, reactions, saves, stories, short and long videos, podcasts, group-scoped content.
4. Groups: group lifecycle, membership, invites, roles, and group visibility.
5. Messaging and notifications: conversations, message membership checks, read state, and notification preferences.
6. Startups and opportunities: startup pages, openings, applications, and their visibility rules.
7. Media: upload intents, private object storage, moderation state, playback/download authorization, deletion and retention.

## Proposed repository layout

```text
beginity/
  beginity-app/         # Next.js web app
  beginity-mb-app/      # Flutter app
  beginity-backend/     # Go GraphQL backend
    cmd/api/                # process entry point and HTTP server
    graph/                  # GraphQL schema, generated code, resolvers
    internal/
      auth/                 # challenges, sessions, authorization context
      config/               # fail-closed environment parsing
      domain/               # business types and invariants
      storage/              # PostgreSQL, Redis, and S3-compatible adapter
      service/              # domain operations and transaction boundaries
      transport/            # GraphQL and health endpoints, middleware
    migrations/             # ordered SQL migrations
    deploy/                 # local compose and production examples
    security/               # threat model and security decisions
  PLAN.md
```

## Data model and privacy rules

- `users`, `profiles`, `phone_challenges`, `sessions`, and `connected_accounts` hold account state. Store phone numbers in normalized form with restricted access; store verification challenges as hashes, expire them quickly, and consume them once.
- `follows` and `connections` are separate directed/accepted relationships with unique constraints and audit timestamps.
- `posts`, `comments`, `reactions`, `stories`, `media`, `groups`, `group_members`, and `content_audiences` carry explicit visibility and ownership. Every read and mutation checks the authenticated principal against the resource and audience in the service layer.
- `conversations`, `conversation_members`, `messages`, `notifications`, `startups`, `opportunities`, and `applications` are scoped by membership/ownership checks. Never trust a client-supplied user ID as proof of identity.
- Media metadata and object keys live in PostgreSQL. Buckets stay private. Clients receive short-lived, narrowly scoped upload/download URLs only after authorization; object keys are generated server-side and never contain user filenames.
- Use cursor pagination with bounded page sizes. Do not return entire follower lists, feeds, messages, or media collections.

## Security baseline

- Authentication is established by one-time, high-entropy challenges and opaque sessions. Store only hashes of challenge/session secrets; enforce expiration, one-time use, rotation, revocation, device/session listing, and replay rejection. Do not log secrets or tokens.
- Authorization is enforced in domain services and rechecked for every object access (including GraphQL nested fields and media URL creation). Deny by default. Group/public/private permissions are explicit and tested against cross-user access.
- GraphQL: POST-only in production, exact web-origin allowlist, bounded request bytes, depth/complexity limits, resolver timeouts, bounded pagination, batched database access, generic client errors, and no production playground or unrestricted schema introspection. Apply cost/rate limits by identity and IP. OWASP specifically recommends input validation, query-cost controls, access control, and disabling insecure defaults. [OWASP GraphQL guidance](https://cheatsheetseries.owasp.org/cheatsheets/GraphQL_Cheat_Sheet.html)
- HTTP: TLS at the trusted edge, strict host/origin validation, security headers, bounded timeouts, request IDs, panic recovery, and trusted-proxy configuration that cannot be spoofed by arbitrary clients. Cookie sessions require `HttpOnly`, `Secure`, `SameSite`, and CSRF protection; native clients use bearer credentials over TLS.
- PostgreSQL: parameterized SQL, least-privilege runtime role, separate migration role, encrypted connections, transaction-scoped timeouts, backups with restore drills, and no database port exposed publicly. Add row-level security only where it can be set and tested safely on every transaction; service authorization remains mandatory.
- Redis: private network only, ACL/password/TLS in deployed environments, bounded key TTLs, no authorization decisions based only on cache state, and no sensitive payloads unless necessary.
- Object storage: private buckets, least-privilege service account, encryption at rest/in transit, upload size/type limits, content sniffing, quarantine/moderation state, short-lived presigned URLs, and lifecycle/deletion reconciliation. No public ACLs or static credentials in clients.
- Operations: secrets manager in deployed environments, pinned container digests, non-root/read-only containers where practical, dependency/SBOM scanning, redacted structured logs, audit events for sensitive actions, alerting, backups, and incident/restore runbooks.

No implementation can honestly guarantee zero vulnerabilities. The acceptance bar is that there are no known unresolved critical/high findings, no authorization bypass in the threat-model cases, security checks run continuously, and external review is completed before production launch. Go's security guidance recommends vulnerability scanning, dependency updates, fuzzing, race detection, and `go vet`. [Go security best practices](https://go.dev/doc/security/best-practices)

## Delivery sequence

### Phase 0 — decisions and contract

- Confirm the production SeaweedFS topology or another S3-compatible provider, email delivery provider, SMS provider, production hosting, and domains.
- Freeze GraphQL naming, cursor pagination, error shape, auth transport, and privacy rules with web and Flutter client owners.
- Keep frontend demo data isolated until API contract and auth are ready.

**Exit:** architecture decision record, data classification, threat model, schema review, and local environment documented.

### Phase 1 — secure foundation

- Add Go module, configuration validation, health/readiness endpoints, GraphQL endpoint, structured logging, request IDs, timeouts, CORS/CSRF policy, query limits, and graceful shutdown.
- Add PostgreSQL/Redis connection lifecycle, migration runner, local compose, non-root container, and CI checks.

**Exit:** clean startup/shutdown; health checks correctly reflect dependencies; invalid production config fails closed; no secrets committed; migrations apply/revert safely.

### Phase 2 — identity and profiles

- Implement one-time email sign-in, session issuance/rotation/revocation, onboarding, profile edit, phone verification, avatar/banner upload.
- Require email/SMS adapters and deliverability settings before enabling live challenges.

**Exit:** replay, expiry, brute-force, account-enumeration, session-fixation, and cross-account profile tests pass.

### Phase 3 — network and content

- Implement follows, connections, feed, posts, inline comments, reactions, saves, search, stories, short/long video, and podcast metadata.
- Enforce audience and group membership in queries and mutations; use cursor pagination.

**Exit:** public/private/connection/group permission matrix and object-ownership tests pass.

### Phase 4 — groups, messaging, opportunities

- Implement groups, invites, messages, notifications, startup profiles, opportunities, and applications.
- Add transactional outbox/background worker for notifications and moderation events.

**Exit:** membership/ownership checks, idempotency, rate limits, and delivery retry behavior validated.

### Phase 5 — media and production operations

- Connect the S3-compatible storage adapter to the chosen production service; add virus scanning/quarantine, authorized playback/download, retention, and deletion.
- Configure production TLS, secrets, private networks, backups, restore drills, dashboards, alerts, and incident runbooks.

**Exit:** security review, dependency/image scans, load limits, restore test, and external penetration test completed before launch.

### Phase 6 — client migration

- Replace demo seams in `../beginity-app/lib/api.ts` and Flutter repositories under `../beginity-mb-app/` one domain at a time.
- Use generated GraphQL client types where practical; keep tokens out of browser storage and logs; add refresh/re-auth handling.

**Exit:** web and mobile parity for auth, profiles, feed, network, media, groups, messages, notifications, and opportunities; demo adapter removable without UI rewrites.

## Immediate implementation order

1. Maintain the isolated `beginity-backend/` module and local service configuration.
2. Add schema-first GraphQL and health/readiness with request limits and fail-closed configuration.
3. Add migrations for identity/profile/social primitives and establish the authorization test matrix before feature resolvers.
4. Implement auth before exposing any user-specific GraphQL data.
5. Add media only after the production S3 topology, least-privilege policy, and upload threat model are reviewed.

## Production launch gates

- No default credentials, public database/cache/object-storage ports, or publicly readable buckets.
- Every resolver has an explicit auth/visibility decision; unauthenticated and cross-user negative cases are covered.
- GraphQL query/body limits and rate limits are active; no unbounded list resolver.
- One-time links/challenges expire and cannot be replayed; sessions rotate and revoke.
- Restore drill, deletion/retention check, dependency/image scan, and penetration-test findings are reviewed.
- S3 provider licensing, image provenance, topology, IAM policy, encryption, backup, and restore are confirmed for the actual production environment.
