# Agent capability: generation-attempt audit rules

The repository-root `AGENTS.md` remains authoritative. These additional rules apply to this capability and its repository/domain subdirectories.

## Required invariants

- Carry the exact positive `generation_attempt` returned by `ClaimMediaGeneration` into `ImageGenerationRequest` and its audit. Never fetch the candidate's current attempt after external work, infer it from timestamps/filenames, or backfill legacy audit rows.
- A governed image request must confirm its durable `started` audit before invoking the image provider. A database error, duplicate candidate/attempt pair, or missing returned audit ID stops dispatch. A committed INSERT whose acknowledgement is lost does not permit a replay.
- Finish only the same audit ID, candidate ID and attempt number, guarded by `status='started'`. A late old worker may finish its own audit, never a newer attempt's audit. Do not replace this with an upsert or an update by candidate ID alone.
- Bound audit writes to five seconds. Terminal evidence may outlive a cancelled worker context; a terminal write failure must never trigger another provider request. Preserve the existing candidate-level uncertain-outcome quarantine.
- Keep `latest_audit_*` backward compatible, but do not treat it as current-attempt evidence. Only `current_attempt_audit` is matched by the persisted pair; a NULL legacy attempt is unknown, not zero or the candidate's current attempt.
- Reconciliation remains a bounded, protected, read-only query. No lease reset, retry, automatic attachment, publication, compensation or permission escalation belongs in that query.
- Audit evidence is not proof of provider-side idempotency, dispatch, billing, or a completed candidate link. Missing evidence is not proof that no external side effect occurred. No prompt, credentials, raw provider errors or image bytes belong in these audit records.
- Candidate deletion must retain audit history through the existing nullable foreign key. Schema upgrades must preserve old terminal rows and tolerate old writers without fabricating correlation.
- An ImageGenerator invocation is not inherently one HTTP request. Keep OpenAI-compatible and Gemini image protocol selection before dispatch, prohibit error-driven image endpoint fallback, and retain actual HTTP-server request-count regressions. Text-generation negotiation is a separate compatibility contract.
- A governed `started` row must carry only bounded, non-secret correlation evidence: Provider profile ID, normalized vendor, SHA-256 configuration fingerprint and a unique local dispatch ID. Never store prompts, credentials, plaintext private endpoints, raw errors or image bytes. The dispatch ID is local evidence, not a Provider idempotency key.
- Preserve bounded upstream request/account evidence on the same exact attempt when a Provider supplies it. Only the official OpenAI host may receive the local dispatch ID as documented `X-Client-Request-Id`; compatible/custom gateways must not receive that header. OpenAI `x-request-id`, Anthropic `request-id`, and Gemini GenerateContent `responseId` are diagnostic correlation evidence, not retry permission, billing proof or a cross-vendor idempotency contract. Reject/ignore malformed or oversized opaque evidence rather than letting it break audit persistence.
- Generate the exact storage name only after a valid image response, persist that name and its store URL on the same `started` row, and confirm the write before calling object-store `Put`. If this locator write or its acknowledgement is uncertain, stop before `Put`; never regenerate. The locator is planned-location evidence, not proof the object exists.
- Never let ordinary `CancelMediaGeneration` release a claimed `generating` attempt. `ClaimMediaGeneration` must reject **every** previously claimed positive attempt without an independently retained `ai_media_generation_recovery_decisions` row for that exact (candidate,attempt), regardless of legacy `failed`/`cancelled` status.
- A separate authenticated manual-resolution route inherits AI Manage + AAL2 + recent MFA and additionally requires Blog `ManageSite`. The reviewer principal is from the trusted session, never JSON. An explicit positive attempt, non-sensitive ticket reference and three separate Provider/object/billing attestations must accompany the request.
- The reviewed-release transaction must lock/fence the exact candidate/attempt, atomically persist status and a unique append-only decision, and reject duplicate/stale/active non-uncertain attempts. No Provider call, image attach, publication, object DELETE, lease reset, or automatic re-generation belongs in the decision. A later new generation is a separate human-triggered action.
- Keep stored image bytes on any initial `CreateMedia` error, including cancellation, zero returned ID and `sql.ErrNoRows`. The metadata INSERT may already have committed. This port does not provide the final candidate CAS's definitive-miss guarantee. Do not delete, re-generate or automatically collect possible orphans; this also applies to direct editor images.

## Provider connection checks

- Select text or image modality from the same persisted profile snapshot used to construct the client before dispatch: explicit Gemini Predict / Imagen model families and recognized OpenAI image model families select image; otherwise an image-only default role selects image, and text/both/unassigned defaults select text. The existing adapter protocol configuration still determines the endpoint; this does not add native image endpoints or infer support for arbitrary model names.
- Never invoke image generation because a text connection check failed, or vice versa. Preserve the actual selected operation's error, existing narrow text protocol negotiation, and image no-replay. A connection check may incur Provider charges and is not a governed Agent or Media Candidate audit.

## Approval transition acknowledgement

- Claim, reject, complete and target-link approval transitions require acknowledgement of exactly one affected row. A missing row is a conflict; an unknown count or storage error is not a conflict and must stop execution. A committed claim with lost acknowledgement must not authorize business effects or a second completion write. Preserve the existing atomic business-effect and approval completion contracts.

## Model execution authority

- Only a Tool actually offered in the current model request may be invoked. Check the entire returned batch before any Tool dispatch, even if its names appear in a locked Skill. The last synthesis turn offers no Tools and rejects unsolicited calls. Model usage is recorded before this check; a rejected response must fail the run.
- Dry-run offers only read/propose Tools and never executes write-risk Tools (including direct content creation and image-task creation); preview proposals do not create approval records. Reject unexpected writes before dispatch. Dry-run still creates run/usage records and may use the configured Provider; it is not free or a globally side-effect-free transaction.
- Runner consumes the narrow versioned model-management port. Preserve strict Workflow resource authorization and existing publication/approval behavior for normal runs.

## Execution claim and terminal evidence

- Confirm the one-way queued-to-running claim before loading execution inputs or calling a Provider. A missing or uncertain claim acknowledgement never authorizes dispatch, notification of a failed run, or terminalization by that worker. There is no automatic lease reset or reclaim.
- Only the acknowledged claimant attempts the guarded running-to-terminal transition; one short transaction covers Run state and MediaCandidate token metadata. Bound terminal writes to five seconds independently of worker cancellation. Never rewrite success as failure or retry an unconfirmed terminal transaction. Workflow must not treat a nonterminal Agent row as a successful model step.
- Preserve observed input/output tokens on failure, including a failed usage insert. Monthly usage includes active, failed and cancelled runs: reconcile each run's ledger and aggregate using their per-component maximum, without adding both. Keep the existing run-creation-month boundary. Deleting a terminal Run must preserve only its per-run component-wise maximum of aggregate counters and request-ledger sums in `ai_agent_run_usage_archive`, in the same PostgreSQL delete transaction. The archive is immutable, has no Agent FK, stores no prompt/Tool/provider response, and zero observed tokens are not proof of zero billing. This minimal snapshot preserves the existing monthly budget calculation after direct and Workflow-owned Run deletion. This is observed local usage, not an exact upstream invoice or a hard cross-month budget guarantee.

## Text HTTP dispatch evidence

- Governed Agent text turns attach an audit observer at the actual HTTP dispatch boundary. Confirm a new started row for the running identity before each explicit client.Do, including negotiation and bounded retries. No dispatch on missing/uncertain acknowledgement; no fallback/retry on unconfirmed outcome evidence.
- Record only bounded operation/stream flags, exact selected Provider profile identity and fingerprint, local turn/sequence and optional vetted upstream header IDs. No prompt, Tool arguments, responses, URLs, credentials or raw upstream errors in this ledger. The terminal observation describes HTTP headers or a transport-unknown result, not successful decoding, provider receipt or billing.
- Return the exact profile snapshot used to construct the text client and attribute usage events to the actual client, not the queued Run's intended model. Preserve the historical queued metadata contract.
- The nullable live Run link may disappear on deletion; original Run ID and dispatch facts remain. No fabricated historical dispatch rows, public audit API, recovery/replay permission, or usage-retention policy is introduced.

The scoped regression suite must count real HTTP requests, including failures before and after audit acknowledgement, and exercise dispatch identity, status guards, and Run deletion against migrated PostgreSQL. Test explicit and default profile snapshot consistency and actual usage attribution.

A failed text stream must never reach Tool dispatch or success finalization. Preserve its observed usage in the same run ledger and terminal totals even when no executable response exists; do not invent zero-token observations for failed calls with no usage. A result carrying observed usage must not authorize generic retry even if it also carries a rejection error.

## Decoded Provider response evidence

- An HTTP 2xx dispatch is only header receipt. The provider must persist one separate decode outcome (`decoded`, `invalid`, `incomplete`, `rejected`) after parsing. If that acknowledgement is uncertain, return no text or Tool calls, preserve observed tokens only, and never retry.
- Keep transport status and decode status separate; only a 2xx response may receive a decode outcome, exactly once. HTTP errors and transport-unknown attempts have no decode state.
- Governed Agent non-stream OpenAI, Anthropic and Gemini text responses require protocol-specific completion and a valid Tool batch. Preserve observed usage on invalid, incomplete or rejected results; return no partial output and never retry such responses. Non-Agent validation and image behavior remain separate.

## Regression evidence

Retain the unit tests in `generation_attempt_audit_test.go`, real-database tests in `generation_attempt_audit_integration_test.go`, the migration upgrade test in `../migrations/generation_attempt_audit_integration_test.go`, and the existing media-generation fencing/reconciliation suites. Database skips are not database acceptance; run the repository's disposable PostgreSQL gate.

`generation_persistence_integration_test.go` exercises the full generation entrypoint with a real local HTTP provider, migrated PostgreSQL and real local media bytes, including committed-before-ACK-loss faults. `../provider/image_no_replay_test.go` counts actual HTTP requests across protocol and failure modes. Ordinary upload parity is covered separately by `../media/controller/upload_persistence_integration_test.go`.

Operational interpretation and remaining limitations: `../../../docs/quality/media-generation-attempt-audit.md`. Issue #338 remains open until provider-specific recovery and other outstanding approval boundaries are actually verified.

## Locked Skill execution limits

- A queued Run uses its persisted Skill version, while the current Agent may have been rebound to a newer Skill. At admission and execution use the lower of each locked Skill limit and the current Agent override (steps, input, output); a newer version's otherwise-valid override must never widen an older Run's authority or turn its final synthesis turn into a Tool-enabled turn. Management validation remains unchanged. This does not snapshot every mutable Agent field or turn approximate input limits into exact Provider billing caps.

- Check the assembled logical model input before each Provider invocation: include the complete publication, Workflow scope, preview and final-synthesis instructions, message history and the actually offered Tool names, descriptions and parameter schemas. A rejected turn must not dispatch or fabricate usage. This is the existing four-bytes-per-token local estimate, not exact Provider serialization, tokenization, or billing.

## Workflow child execution mode

- Bind the requested live/preview mode to the persisted parent Workflow Run's `dry_run` and exact Workflow version in the same SQL statement as the Agent queued-to-running claim. Standalone runs with neither Workflow link are live only. Missing or mismatched Workflow identity and mode mismatches must not claim, dispatch, notify or terminalize. Do not infer a missing parent from runtime input or change the persisted mode. This uses existing durable parent evidence; it cannot reconstruct historical rows whose two Workflow links have both been erased.


- A Workflow-linked Agent Run must carry its validated Step ID and iteration index. Persist the new child and its unique (Workflow Run, Step ID, iteration) admission in one PostgreSQL statement before any Provider dispatch. Retain the original Agent Run ID and coordinate independently of Run deletion; never reopen a coordinate through ordinary lifecycle operations. A duplicate or uncertain insert is not permission to return an existing child or dispatch. The child claim requires the exact admission, matching Agent/version and a running parent in the requested mode. Historical linked rows without admissions fail closed; do not backfill them from output or infer dispatch/billing from missing audit evidence. This is local correlation, not Provider idempotency or replay authorization.

## Outward failure diagnostics

- Agent Run and rejected Tool Call error messages, failure notifications and the shared image Provider error presentation must use fixed local classifications, not keyword filtering or arbitrary wrapped error text. Text Provider failure codes retain their existing typed classification and fixed message. Keep original execution errors on the internal Runner return path; never change claim, finalization, usage, Tool dispatch or Provider retry authority to redact a message. Historical messages and arbitrary successful output payloads remain separate review boundaries.

- Agent Run list/detail HTTP responses and nested Tool Call diagnostics must also project historical or mixed-version failure fields into fixed local messages and known Provider codes. Keep exact known local messages only, never arbitrary suffixes or unknown codes; preserve stored evidence, internal Runner reads, identity, usage and business payloads. This is a read boundary, not a migration or replay authorization.

- Both Agent-owned event read paths (Workflow Run and Media Candidate events) must use the Workflow domain's shared image failure event response projection. Do not expose historical Provider cause strings or rewrite event storage; preserve unrelated event payloads and all recovery/dispatch boundaries.
