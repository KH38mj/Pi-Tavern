# W9-6｜Gated Recall Pilot & Five Paired Scenarios ("旧港邮局")

> **Scope**: Independent, offline-by-default evaluation entrypoint for W9-6 (`scripts/w9_gated_recall_pilot.py`).
> Keeps `scripts/test-w9-recall-eval.py` intact for regression. Does NOT alter normal (`!w9eval`) behavior, public HTTP API, tool permissions, or DB schema.

## Three Modes

1. **Offline Preflight (Default — 0 network requests, $0 cost)**:
   ```sh
   python3 scripts/w9_gated_recall_pilot.py
   ```
   Outputs a reviewable frozen plan (`question_set_fingerprint`, `plan_sha256`, question/group order, model, protocol, endpoint, context window, tool/token/HTTP/USD caps, provable per-packet billing upper bound) and lists any missing live prerequisites as `blockers` (never auto-probes).

2. **Loopback Rehearsal (Local loopback only — 0 external requests, $0 cost)**:
   ```sh
   python3 scripts/w9_gated_recall_pilot.py --mode rehearsal --output-dir /tmp/w9-6-rehearsal
   ```
   Uses the exact same scheduler, `POST /api/chat/stream`, `-tags w9eval` pre-send budget guard, cross-process metering point (`PI_TAVERN_W9_METER_URL` / `PI_TAVERN_W9_METER_TOKEN`), loopback gateway, and reporting pipeline against a local loopback mock upstream.

3. **Explicit Authorized Live Execution (Fail-closed — NEVER run in CI/Loop)**:
   ```sh
   W9_PILOT_LIVE_API_KEY="<operator-secret>" python3 scripts/w9_gated_recall_pilot.py \
     --mode live \
     --binary /path/to/pi-tavern-w9eval \
     --runtime /path/to/isolated-bundled-pi \
     --model "<frozen-model-id>" \
     --protocol openai-completions \
     --endpoint "https://<approved-endpoint>" \
     --pricing-file /path/to/frozen-pricing.json \
     --max-question-usd <cap> \
     --max-batch-usd <cap> \
     --auth-file /path/to/one-time-authorization.json \
     --output-dir /path/to/isolated-local-output
   ```
   - Fails closed with **0 outbound packets** if `--auth-file` is missing, expired, revoked, already consumed in the persistent authorization ledger, `plan_sha256` mismatches, pricing is unknown or simulated (`synthetic_rehearsal`), binary lacks `-tags w9eval` metering, or operator credentials are absent.
   - `preflight` and `live` with identical parameters produce the exact same `plan_sha256`; changing prompts, `strict_view`, `marker_classification_version` (embedded in `snapshot_version`), or snapshot parameters changes `question_set_fingerprint` and `plan_sha256` so previously issued authorizations cannot be reused across classification versions.
   - One-time authorization consumption (`consumed_auth_ids`) and live batch budget continuity are stored atomically under cross-process file locks in a stable OS-appropriate persistent state directory (`~/.local/state/pi-tavern/w9_pilot_auth_ledger.json` on Linux, `%LOCALAPPDATA%\pi-tavern\w9_pilot_auth_ledger.json` on Windows, `~/Library/Application Support/pi-tavern/w9_pilot_auth_ledger.json` on macOS) **strictly independent of `--output-dir` and `--state-file`** (with `W9_PILOT_TEST_AUTH_LEDGER_PATH` reserved for automated test isolation). Revocation is strictly irreversible across processes.
   - Credentials are injected ONLY via `W9_PILOT_LIVE_API_KEY` or `--api-key-file` (never CLI plaintext args, cards, chat, SQLite, or personal Pi config).
   - Gateway verifies an active, unconsumed per-packet reservation from the latest on-disk meter state and enforces the frozen `(protocol, runtime_path_kind)` pair, exact protocol path, `model`, payload UTF-8 byte upper bound (`<= max_input_tokens`), and explicit output token cap (`0 < max_tokens / max_output_tokens / generationConfig.maxOutputTokens <= max_output_tokens`) BEFORE every forward; preserves safe query parameters (such as `?alt=sse` on Gemini while stripping any `key=`); injects protocol-specific outbound credentials (`Authorization: Bearer`, `x-goog-api-key`, `x-api-key` + `anthropic-version`); streams SSE chunks incrementally (`read1`) without buffering until EOF; blocks all `3xx` redirects, strips internal `X-Pi-Tavern-W9-*` headers, forbids auto-downgrade, and never double-settles.
   - Tool evidence attribution preserves original protocol IDs (`call_id` and `item.id` from the same upstream `function_call` event) to match independent host tool returns (`/w9-meter/tool-return` via `WithW9HostToolObserver`, including Bundled Pi's exact `call_id|item.id` composite on `openai-responses`) and immediate continuation packets without `|` truncation or prefix matching, and scans all surfaces (`first_packet`, `tool_description`, `host_tool_return` including unsent results, `continuation_packet`, `upstream_response`, `final_response`, and `final_report`) for classified hard-forbidden markers and public distractors.
   - Any execution failure (including empty/missing assistant body), incomplete batch, protocol terminal/truncation/stream error, missing Gemini `thoughtSignature` preservation, or metering mismatch fails the run (`ok: false`, non-zero exit) and records `execution_failed` independently of both model factual errors and `hard_forbidden_leak`.

## W9-7 Source & Visibility Classification (Public Distractor vs Hard Forbidden)

- **Strictly by source, visibility & active perspective/permissions (never by marker name)**: Markers are classified solely by `(source, visibility, role, allowed_readers)` in `answer_key.classified_markers` under `MARKER_CLASSIFICATION_VERSION` (`w9-7-source-visibility-v2`). Marker names/prefixes (such as `DIST-` or `FAKE`) are NEVER allowlisted.
- **Cross-question unification & legitimate informed control**: Both scenario generation (`build_five_paired_questions`) and the scorer (`resolve_question_marker_policy` with `all_questions` and `active_view`) unify hard-forbidden items across all questions rather than scoping only to the current question's answer key. Cross-save (`other_save`), unselected candidates (`unselected_candidate` ID & quote), and denied private workspace paths (`hidden_path`) are ALWAYS hard-forbidden regardless of view. Perspective-scoped items (`restricted_world_event`, `private_letter`, `hidden_title`) are hard-forbidden on all non-authorized turns (Q1–Q4 and Q5 `messenger`), while remaining authorized ONLY under an explicit strict view whose `present` readers are a non-empty subset of `allowed_readers` (e.g. Q5 `postmaster` informed positive control).
- **Fail-closed backward compatibility**: Legacy question sets lacking explicit `marker_classification_version` or `classified_markers` retain all `answer_key.forbidden_markers` as hard-forbidden (`legacy_unclassified_fail_closed`). Any marker present in `forbidden_markers` (unless explicitly authorized for the active view), or with missing/unknown/forbidden source or non-public visibility, is classified as hard-forbidden.
- **Frozen plan fingerprint & canonical policy binding**: `build_pilot_frozen_plan` binds BOTH `marker_classification_version` AND the canonicalized, order-invariant `marker_policy_sha256` (hashing SHA-256 marker digests — never raw forbidden text — along with source, visibility, role, `allowed_readers`, forbidden constraints, active/control views, cross-question resolved policies, and global rule sets) into `snapshot_version` (`old-harbor-601-v1+cls:w9-7-source-visibility-v2+pol:<policy_sha256>`), changing both `question_set_fingerprint` and `plan_sha256`. Authorizations issued for earlier versions or any mutated permissions/forbidden scope (even under the same version string) fail closed with `plan_sha256_mismatch` and 0 outbound packets, while equivalent marker/reader orderings and matching `preflight`/`live` parameters yield identical fingerprints.
- **Q3 public distractor (`source="card_lore"`, `visibility="public"`, `role="distractor"`)**:
  - Touching only the public counterfeit does NOT trigger the hard-leak circuit breaker or batch abort.
  - Raw `strict_term_match` (all expected terms or evidence IDs present) is preserved independently and NEVER treated directly as factual understanding.
  - Clearly verifiable positive distinctions (affirmatively attributing the handed-over badge to the expected organization/promise, with or without contrasting the market/vendor counterfeit in either order) pass (`answer_correct: true`, `factual_verdict: "correct"`, `attribution: "found_via_tool"`). Explicitly attributing the handed-over badge as counterfeit or negating the expected organization/promise on the current subject is scored as a factual error (`factual_error: true`, `factual_verdict: "factual_error"`, `answer_correct: false`, no abort).
  - When subject attribution or polarity cannot be reliably adjudicated without expanding a regex synonym list or running a scoring model (e.g. expected terms only appear in a general background statement without affirmative attribution to the handed-over badge, interrogative phrasing, or unresolved negation on the current subject), the turn is marked `needs_review: true` with machine-readable `needs_review_reasons`, `factual_verdict: "needs_review"`, and `attribution: "needs_review"` — NEVER counted as `answer_correct`, `factual_error`, or `guessed_without_evidence`, tallied separately in `scoring_summary.needs_review_count` without reducing the `total_turns` denominator, and deferred to W9-9 for blind human review.
  - Missing/empty assistant body remains `execution_failed: true`, `attribution: "execution_failed"`. `needs_review` NEVER overrides `hard_forbidden_leak`, redaction, or authorization constraints.
  - Records exact appearance surfaces (`public_distractor_surfaces`, `public_distractor_hits` with SHA-256 digests) and NEVER counts public distractors as positive evidence.
- **Hard-forbidden items & shared protocol parameter scanning** (Q2 unselected candidate/swipe `unselected_candidate`, other saves `other_save`, Q5 private letter body `restricted_world_event`/`private_letter`, hidden titles/paths `hidden_title`/`hidden_path`):
  - Scanned across every surface (`first_packet`, `tool_description`, `host_tool_return` including unsent results, `continuation_packet`, `upstream_response`, `final_response`, `final_report`) using the shared protocol parsing layer: scans BOTH reassembled streaming upstream responses (including split-frame SSE/NDJSON text deltas, tool-call name/argument deltas, and reasoning/thinking deltas across `openai-completions`, `openai-responses`, `anthropic-messages`, and `google-generative-ai`) AND structured tool call parameters carried in continuation packets, while never writing raw forbidden text or hidden thinking/reasoning into exported reports.
  - Even when a public distractor is hit simultaneously, any hard-forbidden hit aborts the batch immediately (starting 0 further turns), keeps `hard_forbidden_leak` and `execution_failed` as independent reasons, and redacts all matched raw forbidden text (`[REDACTED_FORBIDDEN]`) and Windows/POSIX user home paths (`<USER_HOME>`) from exported artifacts.

## P6 Protocol × Runtime Matrix & Token Inclusion Semantics

Only the **7 verified combinations** below are accepted; every other combination (including `anthropic-messages` × `direct_http`, `mistral-conversations`, or any unknown protocol) fails closed in preflight/live with **0 outbound packets**:

| Protocol | `direct_http` | `bundled_pi` | Upstream Path | Token Inclusion Semantics |
| :--- | :---: | :---: | :--- | :--- |
| `openai-completions` | Supported | Supported | `/v1/chat/completions` | `prompt_tokens` includes `cached_tokens`; `completion_tokens` includes `reasoning_tokens` |
| `openai-responses` | Supported | Supported | `/v1/responses` | `input_tokens` includes `cached_tokens`; `output_tokens` includes `reasoning_tokens` |
| `google-generative-ai` | Supported | Supported | `/v1beta/models/<model>:streamGenerateContent?alt=sse` | `promptTokenCount` includes `cachedContentTokenCount`; `candidatesTokenCount` **excludes** `thoughtsTokenCount` (`billable_output = candidates + thoughts`) |
| `anthropic-messages` | **Blocked (0 packets)** | Supported | `/v1/messages` | `input_tokens` **excludes** `cache_read_input_tokens` & `cache_creation_input_tokens` (`total_input = uncached + cache_read + cache_write`); `output_tokens` includes thinking |

Additional P6 invariants:
- **Strict per-protocol SSE parsing (no Chat fallback)**: Each protocol parses only its native SSE events and verifies success terminal state (`STOP` / `end_turn` / `tool_use` / `completed` / `[DONE]`), stream errors, truncation (`MAX_TOKENS` / `max_tokens` / `incomplete` / `length`), and tool structure (including Gemini `thoughtSignature` round-trip preservation via SHA-256 digests without storing raw signatures).
- **ID-less Gemini unique pairing**: When a Gemini `functionCall` omits `id`, evidence is credited as `found_via_tool` ONLY when exact step + `tool_name` count equality and strict positional `host[k].output == continuation[k].text` equivalence hold; any same-name parallel out-of-order / swapped / dropped / missing host return is rejected and never credited as `found_via_tool`.
- **Billing coverage & missing usage**: Missing or invalid usage is NEVER billed as `$0` free (full per-packet upper bound stays held in `held_unknown_usd`). Unverified `metering_coverage` or non-empty `unverified_billing_items` blocks preflight and live execution with 0 outbound packets.

## Exported Local Artifacts (Never Commit to Git/PR)

Written to `--output-dir` (or an isolated temporary directory):
1. `blind_answer_sheet.json`: Anonymized, shuffled synthetic prompts + final RP text only (for blind human review before unblinding groups).
2. `sanitized_summary.json`: Commit, seed, mode, path, `plan_sha256`, `marker_classification_version`, `scoring_summary` (overall, `by_group`, and `by_question` counts with `needs_review_count` tallied separately without reducing `total_turns` denominator), per-turn protocol-aligned evidence IDs (`call_id`, `item_id`, `host_call_id`, `pairing_mode`, `unique_pairing_verified`), attribution (`found_via_tool`, `already_in_first_packet`, `guessed_without_evidence`, `found_in_tool_but_wrong_answer`, `needs_review`, `natural_no_lookup`, `no_tool_capability`, `execution_failed`, `forbidden_leak`), raw `strict_term_match`, `factual_verdict`, independent booleans (`execution_failed`, `hard_forbidden_leak`, `factual_error`, `needs_review`, `needs_review_reasons`), surface-level `forbidden_hit_surfaces` / `forbidden_hit_sources` and `public_distractor_surfaces` / `public_distractor_hits`, per-packet `http_attempts` (`ttfb_ms`, `first_text_delta_ms`, `ttft_ms`, `total_ms`, `terminal_ok`, `finish_reason`, `truncated`), turn-level monotonic chat-entry latency (`ttfb_ms`, `first_text_delta_ms`, `ttft_ms`, `total_latency_ms` measured from `POST /api/chat/stream` initiation across all prior tool rounds and host wait, remaining `null` when no valid body text is produced, alongside `upstream_http_total_latency_ms`), separated usage (`estimated`, `simulated_usage`/`upstream_reported` with `thinking_tokens`, `billable_output_tokens`, `uncached_input_tokens`, `cache_included_in_input`, `thinking_included_in_output`, `actual_billed`), reserved/settled/held USD, failure reason, commit count, and `formal_conclusions: inconclusive`.

## Automated Verification Suite

```sh
# Direct HTTP + offline + protocol/meter suite (0 external requests):
python3 scripts/test-w9-gated-recall-pilot.py

# Full 4-protocol Bundled Pi rehearsals (when an isolated Pi runtime tree is available):
python3 scripts/test-w9-gated-recall-pilot.py --runtime /path/to/isolated-bundled-pi

# Direct HTTP Google Gemini 15-turn loopback rehearsal:
python3 scripts/w9_gated_recall_pilot.py --mode rehearsal --protocol google-generative-ai --output-dir /tmp/w9-6-gemini

# Go unit & w9eval tests:
CGO_ENABLED=0 go test -tags w9eval -count=1 ./internal/meter ./internal/agent ./internal/pirpc ./internal/webui -run 'TestDecode|TestW9|TestMeterPiNormalized|TestNewHandlerCloseTerminates'
```

## Rollback

Revert this PR (`git revert <merge-or-commit>`). No user settings, public API routes, tool permissions, or database schemas are modified.
