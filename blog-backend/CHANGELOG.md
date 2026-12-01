# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/),
and this project adheres to [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Fixed

- Canonicalize External Capability authentication failure source addresses with the same identity function as authentication admission, while preserving independent quota windows.

- Scope External Capability client quotas to the persisted client ID rather than the credential display prefix, so key rotation preserves the quota and unrelated clients cannot share a prefix-based counter.

- Bound External Capability Bearer authentication attempts by source before credential lookup, keeping the separate failure and client quotas and failing closed on limiter errors.

- Reject non-object External Capability invocation envelopes and explicitly supplied non-object arguments before Tool dispatch, matching the existing OpenAPI schema; preserve omitted-arguments defaults and bounded JSON errors.

- Project historical Agent and Workflow failure notification bodies into fixed summaries on notification and Analytics alert reads; preserve stored evidence, links and unrelated notification content.

- Redact historical image generation failure event diagnostics at Workflow and Agent read boundaries without rewriting stored evidence or unrelated event payloads.

- Redact historical Workflow Run and Step diagnostics on admin reads, including model checkpoint root error fields and failed ForEach item wrappers, without modifying source evidence or unrelated business payloads.

- Redact historical Agent Run and Tool Call diagnostic fields at the Run list/detail HTTP boundary without changing stored evidence or internal execution reads.

- Redact nested Agent failure codes and messages when serializing new failed Workflow model checkpoints; preserve child identity, status, usage and successful output contracts without rewriting source or historical records.

- Redact Agent Run, rejected Tool Call and failure-notification diagnostics using fixed local classifications, including typed text Provider messages; the shared image error presentation no longer forwards arbitrary cause text.

- Redact arbitrary Workflow execution failure causes before storing Run/Step/event/iteration diagnostics or sending failure notifications; retain locally classified Agent and empty-resource diagnostics.

- Preserve the actual client correlation header flag on audited text transport failures instead of inferring it from the presence of a local audit observer. No new header, replay, or upstream receipt guarantee is introduced.

- Require exactly one acknowledged row for approval claim, rejection, completion and target linkage. Preserve unknown storage failures rather than reporting a reviewer conflict; an unconfirmed claim cannot dispatch an effect.

- Persist each Workflow model child admission with its exact Step ID and iteration coordinate in the same PostgreSQL statement; retain the admission after child deletion and require it at claim, observation and checkpoint reuse. Historical linked children without evidence fail closed; this does not authorize Provider replay.

- Bind Agent execution claims to the persisted Workflow parent mode and version; reject live/preview mismatches and incomplete Workflow links before Provider dispatch without changing standalone live admission.

- Apply the locked Agent input estimate to the complete model input envelope before Provider invocation, including publication, preview and final-synthesis instructions and actually offered Tool definitions. Reject oversized turns without dispatch or fabricated usage; retain the approximate byte-based contract.

- Cap Agent execution overrides at the Run's locked Skill version limits, even when the Agent was rebound after queueing. Preserve the locked final synthesis turn and output cap; retain valid tighter overrides.

- Retain observed Workflow usage in acknowledged failure transitions, including a failed phase following a human-interaction resume. Do not erase earlier usage or retry unconfirmed failure writes; uncertain execution evidence remains quarantined.

- Serialize explicit Workflow retry admission per source Run; reject another admission while a direct retry is queued, running, waiting for user or awaiting approval, including disjoint iteration selections. This guards concurrent admission, not terminal replay or external idempotency.

- Preserve observed Workflow token totals across acknowledged human-interaction resume phases. Atomically add only newly executed step usage at each guarded completion, reject negative deltas, and keep zero-work resumes from clearing prior counters. Unconfirmed and failed phase usage reconciliation remains separate.

- Distinguish Agent execution failures from invalid Workflow definitions. Carry typed OpenAI text failure codes into Agent runs and show fixed, non-secret cause summaries in Workflow step/run errors and failure notifications instead of only `invalid workflow: Agent run N failed`. Put the final upstream cause before streaming-negotiation context in Provider errors; do not copy raw Provider bodies into Workflow summaries or rewrite historical failures.
- Map namespaced Agent tools to bounded, collision-checked OpenAI wire names for Responses and Chat Completions, including streaming, forced tool choice and assistant history. Restore exact internal tool names before dispatch without changing stored capabilities or authorization; fix workflows rejected with `Invalid 'tools[0].name'` despite successful text-only connection tests.
- Preserve the actual OpenAI text streaming-fallback failure and its typed cause/request evidence instead of returning an obsolete `Stream must be set to true` error. Share negotiation across Responses/Chat, explicitly serialize always/never stream settings, report required-stream configuration conflicts, and limit automatic protocol discovery to initial HTTP 404/405. Add failure-path HTTP-count regressions alongside existing successful streaming/tool tests; keep image-generation no-replay unchanged. See `../docs/quality/openai-text-negotiation-2026-10-15.md`.

### Security

- Bind consumed retry indices to their exact retry Run and verify ownership before dispatch. Historical overlapping admissions remain unowned and cannot execute; removing a competing Run does not resolve ambiguous evidence. Unique extant history is backfilled without claiming external replay safety.

- Record consumed Workflow retry indices in a durable admission ledger independent of retry Run deletion. Reject overlapping terminal retries and retry descendants; allow disjoint selections after active retries finish. Backfill extant history only; previously deleted records and external effects remain unreconciled.

- Stop assigning new ForEach iterations when a worker reports unconfirmed execution evidence, while draining already assigned siblings and retaining their observed usage. Preserve ordinary per-item failure handling and quarantine the batch without claiming in-flight effects were cancelled.

- Restrict partial Workflow retries to one isolated top-level batch with no unrelated effectful steps or model siblings. Revalidate persisted retry scope before dispatch, quarantine missing query snapshots and reject out-of-range selections rather than widening the batch. Selected failed model replay and terminal retry idempotency remain separate concerns.

- Remove the dormant failed scheduled-run requeue path. Duplicate schedule keys return the original persisted Run without resetting its status, version, input, usage or resource/checkpoint evidence. New schedule slots remain independent; no external replay guarantee is implied.

- Bind failed-iteration retry admission to the source run's exact Workflow version and original ForEach parent, rather than the current definition. Prevent a later parent rename/move from silently widening old-run iteration selection; preserve the deleted-Workflow denial and verify the behavior against migrated PostgreSQL.

- Quarantine unconfirmed Workflow child Agent admission and observation. Verify child/parent/version identity before dispatch and after execution, stop on unknown admission/read faults or nonterminal outcomes, and never persist a retryable failed checkpoint from unconfirmed evidence. Keep typed admission rejections, confirmed terminal diagnostics, preview dispatch and existing approval semantics.

- Fail closed on Workflow checkpoint read/decode/insert faults, same-run failed checkpoints, unconfirmed interaction creation and pending-state queries. Preserve running claims rather than creating retryable failures or reporting success; ForEach cannot downgrade evidence faults to partial success. Separate explicit retry and already-dispatched sibling effects remain subject to independent reconciliation.

- Remove automatic startup requeue of claimed Workflow runs. Drain only queued work and preserve existing running rows and their evidence across replica startup. Interrupted external effects require independent operator reconciliation; checkpoint and explicit retry safety remain separate.

- Fence Workflow execution by an acknowledged queued-to-running claim. Losing or uncertain claims cannot fail another worker's run; completion updates require running status and a confirmed affected row, preserving cancellation and terminal state. Bound finalization independently of worker cancellation and never rewrite an uncertain completion as failure. Real PostgreSQL regressions cover duplicate claims, lost acknowledgements and stale completion.

- Fence Workflow Planner initial and correction responses with protocol-specific completion and exactly one offered draft submission (or text without Tool calls). Reject ambiguous Tool batches, preserve the actual correction failure, and decode each response into a fresh envelope. No automatic correction after uncertain Provider outcomes, no Agent audit fabrication, and no image behavior change.

- Select Provider connection-test modality before dispatch using a single persisted profile snapshot. Never issue an image request in response to failed text generation (including auth, quota, transport and decode errors); retain the selected operation's real failure and configured protocol. HTTP-count regressions cover text, image roles, known image models and cancellation.

- Require explicit protocol completion for governed Agent non-stream OpenAI, Anthropic and Gemini text responses, and validate Tool-call identity/arguments before returning executable output. Preserve observed usage and bounded correlation evidence on failure; record the corresponding decode outcome and do not replay. Legacy non-Agent callers and image behavior remain separate.
- Bind RSS and Sitemap absolute URLs to the server-configured Blog OIDC callback origin rather than client-supplied Host/X-Forwarded-Host/X-Forwarded-Proto. Fail closed on invalid/missing configuration and regression-test hostile forwarded headers on real Gin routes. Expand the first-order HTTP error disclosure Go AST guard from ten to sixteen independently scoped non-Connector controllers with positive/negative probes for direct and aliased `err.Error()` serialization. The separately frozen Connector transport risk remains tracked, not implicitly modified.

- Restrict the global 11 MiB multipart allowance to a registered Media upload POST with a parsed multipart media type; forged MIME on non-upload JSON routes now retains the 2 MiB limit. Preserve fixed HTTP 413 for external Capability unknown-length/extra-whitespace JSON overflow, without invoking Tools or leaking one-time API keys; retain previous 400 errors for malformed JSON. Add body-size, route, MIME and actual Bearer API regressions.

- Fix a Page read reliability/security misclassification and reject Page SERIAL/int64 identifier overflow before Get/Update/Delete SQL: confirmed no-row results retain the existing public/admin 404 and hidden-draft policy, while unknown PostgreSQL errors or canceled reads are no longer silently converted into “page not found” and instead return a redacted 5xx. Restore Article numeric-looking Slug fallback after a real missing ID (`sql.ErrNoRows`), but never retry the Slug on SQL failure. Add real PostgreSQL, HTTP secrecy and call-count regressions, and expand the direct HTTP-error AST guard to ten audited capability controllers.
- Harden Media, Site and Taxonomy Controller error transport without changing existing client-facing validation contracts. Media now keeps JPEG/PNG/SVG file and 10 MiB validation messages behind typed allowlisted sentinels, returns fixed 413 for multipart uploads exceeding 11 MiB, and reports unexpected image/XML/file-system faults only through redacted 5xx; referenced media continues returning its existing fixed 409 message. Site settings and category IDs/names retain their localized 400 messages via typed sentinel classification without serializing wrapped database errors. Add handler and faulty-reader regression tests and expand the Controller HTTP response AST guard to eight audited capabilities.
- Finish the next Controller transport-redaction phase for **Knowledge** (embedding Provider and evaluation JSON), **Operations** (AI feedback and review JSON) and **Community** (report/moderation/notification JSON). Nine raw Gin decoder `err.Error()` responses now use fixed safe HTTP 400 messages through the shared `controllerutil` helper; preserve localized public comment validation and existing service/auth contracts. Expand the Go-AST response guard across all five audited capability controllers, with actual Gin handler regression tests.
- Harden AI Management and Workflow Controller transport: redact untrusted JSON decoder/validation fields and raw Provider/Redis/SQL errors instead of reflecting `err.Error()` in 400 responses; classify direct image-generation service failures via typed domain errors and safe 5xx. Preserve exact 256 KiB Workflow/64 KiB Agent 413 limits, cap secret-bearing Provider imports at 1 MiB, retain documented webhook signature errors through typed sentinels, and preserve the editor's missing-default-Provider 409 using `errors.Is` instead of error-text matching. Add HTTP fault-injection and scoped Go-AST regression guards.
- Close the remaining confidential BFF security-coverage gap with real keyset loading and AEAD associated-data tests, fail-closed login and MFA Step-Up navigation, replay-proof registered RP logout callback, stale/foreign/credentialless session middleware rejection, malformed Redis record and missing-refresh protections. Raise `internal/authbff` CI coverage ratchet from 55% to the documented **80% A+ target**, contingent on full final-head CI acceptance.
- Exercise the confidential BFF end-to-end against an isolated TLS OIDC issuer with real signed JWTs, discovery/origin validation, PKCE/state/nonce/audience/ACR binding, same-subject MFA handle rotation, refresh-vs-logout CAS and replacement-token revocation, token-free browser HTTP responses, and issuer/SID-scoped back-channel logout and replay protection. Raise the authbff CI coverage floor from the verified 50% to 55% without altering its 80% A+ target or relaxing full pipeline gates.
- Enforce the exact registered Blog-origin callback for **all** RP-Initiated logout URLs, including the historical optional return-target argument; prevent unregistered destinations from reaching GOSSO. If logout-state initialization fails, clear the local session cookie and return a fixed 503 rather than falsely reporting global logout success. Stop logging raw interactive OIDC callback/Redis error causes; add redis lease, AEAD associated-data, MFA TTL, cookie and config security regressions.
- Fix a Blog Owner authorization transaction flaw: rejected Admin attempts to change an Owner or grant Owner no longer commit earlier display-name or membership writes along with the denial audit. Re-read live actor roles under the authorization lock, use PostgreSQL-valid row locks for Owner transfer, and refuse stale-Owner mutations after concurrent transfers. Redact privileged HTTP errors using typed domain classifications; test against real PostgreSQL.
- Require independently reviewed, exact-attempt, append-only PostgreSQL audit before AI image candidates can be retried after a claimed/uncertain generation; block ordinary cancellation of active claims, and expose site-admin/AAL2/recent-MFA protected manual resolution with bounded non-secret evidence, no Provider replay or automatic media cleanup.
- Capture bounded upstream request/account correlation evidence for governed image attempts: OpenAI request/organization IDs, Anthropic request/organization/workspace IDs, and Gemini GenerateContent response IDs when returned. Forward the local dispatch ID as `X-Client-Request-Id` only to the official OpenAI API host; do not treat any captured identifier as a generic idempotency key or retry permission.
- Persist bounded, non-secret Provider profile/configuration and local dispatch evidence for governed image attempts; persist an exact object locator before object-store mutation so ACK-loss cases remain independently traceable without enabling replay or cleanup.
- Select exactly one Gemini image endpoint before dispatch and remove error-driven `predict`/GenerateContent fallback; model-based auto selection is pre-dispatch only, with real HTTP request-count regressions.
- Select the OpenAI-compatible image protocol before dispatch and remove error-driven endpoint fallback. Auto/empty image protocol now uses Responses once; Chat-only gateways must explicitly select `chat_completions`. Preserve text-generation negotiation and existing image stream-mode semantics; add real HTTP request-count regressions.
- Preserve stored bytes after any unconfirmed initial Media metadata creation in AI candidate generation, direct editor generation and ordinary uploads, including committed INSERT acknowledgements lost before an asset ID is returned. Add full generation and multipart-upload PostgreSQL/local-storage fault-injection tests without introducing automatic cleanup, replay or recovery.
- Fail closed when a configured BFF Secret file cannot be read; optional
  historical AEAD key files remain intentionally empty on first deployment.
- Enforce an absolute BFF session lifetime, make Redis session deletion atomic,
  surface logout-store failures, and require recent explicitly typed
  Back-Channel Logout tokens.

### Added

- Added an S3-compatible media storage backend for uploads and AI-generated images, selected through environment configuration.
- Added a read-only Google Search Console connector with encrypted OAuth refresh credentials and aggregate metrics queries.
- Added database-backed OpenAI and Anthropic Provider Profile management with encrypted API keys.
- Added versioned Provider secret keyrings for online master-key rotation.
- Added configurable AI Agents, Blog Tool capability controls, manual and Cron runs, usage budgets, run history, and approval-only content proposals.
- Added the AI Agent management console and three built-in blog operations templates.
- Added structured Workflow resource inputs for posts, comments, media, operational suggestions, categories, and tags, with resource-page launch shortcuts.
- Added deterministic `resource_query` steps and immutable per-run resource snapshots for audit and retry reproducibility.
- Added persisted resource-query previews, last-match counts, and configurable empty-result handling.
- Added disabled starter Workflows for post-publish review, reported-comment review, and missing-Alt media checks.
- Added opt-in per-resource partial-failure aggregation for `for_each` steps; legacy steps retain fail-fast behavior.
- Added per-resource retry API and run-record action for failed `for_each` iterations, preserving the original input and dynamic-resource snapshot.
- Added bounded `for_each` concurrency and per-resource-type query quotas; existing Workflows remain sequential unless concurrency is explicitly configured.
- Added idempotent Workflow domain events, signed external webhook intake, database event triggers, and exponential replay backoff.
- Added batch retry controls for failed Workflow resource iterations in run records.
- Added sandbox-only connector profiles, encrypted credentials, mock OAuth completion, approval-gated Outbox delivery, idempotency, audit, retry state, and revocation.
- Added per-connector sandbox rate limiting and retryable backoff audit states.
- Added versioned Workflow Intent parsing, deterministic capability templates, dependency matching, and server-compiled standard Workflow drafts.
- Added preflight checks for intent/template contracts, Tool authorization, approval paths, Provider purpose, and image-generation Provider readiness.

### Changed

- Adopt Capability Module as the backend ownership model for complex business areas; the legacy global layer directories are migration buckets rather than destinations for new business ownership.
- Add project-owned Gouno Codegen v1 `module` generation and retain upstream/default `suite` semantics unchanged.
- Move the Page canonical implementation under `internal/page/{domain,repository,service,controller}` while retaining narrow flat-layer compatibility facades.
- Complete the Community Capability Module migration under `internal/community/{domain,repository,service,controller}`: move composition/root consumers to canonical packages or narrow interfaces, extract interaction rate limiting to shared `internal/ratelimit`, route moderation comment reads through Community, remove duplicate Post Comment ownership, remove flat Community facades and root Community domain aliases, and centralize integration DB setup in `internal/testsupport.OpenTestDB`.
- Begin decomposing the mixed content flat bucket by moving Category/Tag persistence to canonical `internal/taxonomy/repository` and Site Settings persistence to `internal/site/repository`; keep `internal/repository/category_repository.go` only as a transitional composite facade until service/controller ownership is migrated.
- Workflow inputs are now compiled and validated with JSON Schema when saved and queued; resource Workflows default to strict run scope.
- Standard Workflow drafts are now compiled from server-owned templates; image Brief drafts carry `format=image_brief` and do not imply real image generation.

### Security

- Require a sufficiently strong workflow webhook secret before production starts with AI Agents enabled.
- Allowed public HTTPS Provider upstreams by default while requiring explicit authorization for private hosts; DNS, resolved IPs, redirects, and forbidden network ranges remain fail-closed.
- Recognized proxy-generated `198.18.0.0/15` Fake-IP results for domain-based Provider URLs without allowing literal benchmark-range URLs by default.
- Required all Agent content changes to pass through conflict-aware human approval.
- Restricted Workflow-derived Tool calls to snapshotted run resources; explicitly discovered resources are read-only and cannot become proposal targets.

## [1.0.1] - 2026-06-13

### Changed

- Include complete module requirements and checksums so rendered projects can run Go tooling immediately.
- Return configuration load and validation errors from `ConfigManager` instead of exiting inside the config package.
- Add baseline configuration validation for generated projects.
- Strengthen template verification to cover downloaded module checksums.

## [1.0.0] - 2026-05-31

### Added

- Complete DDD project scaffold: `cmd/`, `config/`, `internal/` (domain, repository, service, task), `router/`, `middleware/`, `utility/`.
- Cobra CLI with `web` and `generator` commands.
- Viper multi-environment configuration (`development.yaml`, `test.yaml`, `production.yaml`).
- `ConfigManager` thread-safe configuration singleton.
- Gin web server with graceful shutdown.
- `Makefile` with build, run, dev, test targets.
- `.air.toml` for hot-reload development.
- Code generation templates (`domain.tmpl`, `repository.tmpl`, `service.tmpl`, `controller.tmpl`, `task.tmpl`).
- Bilingual README (English / Chinese).
