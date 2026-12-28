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
   - Fails closed with **0 outbound packets** if `--auth-file` is missing, expired, revoked, `plan_sha256` mismatches, pricing is unknown or simulated (`synthetic_rehearsal`), or operator credentials are absent.
   - Credentials are injected ONLY via `W9_PILOT_LIVE_API_KEY` or `--api-key-file` (never CLI plaintext args, cards, chat, SQLite, or personal Pi config).
   - Gateway enforces exact target URL, blocks all `3xx` redirects, forbids auto-downgrade, and never double-settles the cross-process batch meter.

## Exported Local Artifacts (Never Commit to Git/PR)

Written to `--output-dir` (or an isolated temporary directory):
1. `blind_answer_sheet.json`: Anonymized, shuffled synthetic prompts + final RP text only (for blind human review before unblinding groups).
2. `sanitized_summary.json`: Commit, seed, mode, path, `plan_sha256`, per-turn `call_id`-aligned evidence IDs, attribution (`found_via_tool`, `already_in_first_packet`, `guessed_without_evidence`, `found_in_tool_but_wrong_answer`, `natural_no_lookup`, `no_tool_capability`), HTTP attempts, TTFT/total latency, separated usage (`estimated`, `simulated_usage`/`upstream_reported`, `actual_billed`, with `unknown` whenever cache is unknown), reserved/settled/held USD, failure reason, commit count, and `formal_conclusions: inconclusive`.

## Automated Verification Suite

```sh
python3 scripts/test-w9-gated-recall-pilot.py
CGO_ENABLED=0 go test -tags w9eval -count=1 ./internal/agent ./internal/pirpc ./internal/webui -run 'TestW9|TestMeterPiNormalized|TestNewHandlerCloseTerminates'
```

## Rollback

Revert this PR (`git revert <merge-or-commit>`). No user settings, public API routes, tool permissions, or database schemas are modified.
