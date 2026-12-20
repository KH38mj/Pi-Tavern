# Pi-Tavern Architecture & Roadmap

> **Current engineering direction: [B → C](docs/ARCHITECTURE.md)** — bundle an isolated Pi runtime over RPC first; consider the SDK only under [D05](docs/DECISIONS.md). See [implementation stages](docs/IMPLEMENTATION_PLAN.md) and [acceptance gates](docs/ACCEPTANCE.md). The original phases below describe historical milestones, not proof of current parity or security.

## Core Invariants

1. **Tavern storage boundary**:
   All runtime databases (`pi-tavern.db` in SQLite WAL mode), sessions, character state trees (`stat_data`), and long-term FTS5 memories live exclusively inside `./data` (or `--data-dir`), independent of card source folders. Treat source cards as **read-only**. This is not OS sandboxing: the existing external RPC mode can use personal Pi configuration.
2. **Prefix-Cache Supremacy**:
   - Token-0 (`systemInstruction` + tool declarations + constant `constant=true` worldbook entries) is byte-identical across turns.
   - Dynamic timestamps are stripped from system headers.
   - Memory sweep (`ctx_reduce` / compaction) is deferred until idle time exceeds `cache_ttl` (default `1h`).
3. **Chat Rendering Performance (120Hz target; device benchmark pending)**:
   - The shipped frontend is native JavaScript ES modules in `internal/webui/static`, with separate `message-renderer.js`, `message-virtual-list.js`, and `sandbox-bridge.js` modules; it does not use the unused `@tanstack/react-virtual` scaffold in `web/package.json`.
   - Active `<iframe srcdoc>` panels are capped at the newest `2` turns; historical panels collapse into zero-JS static summaries with click-to-hydrate.
   - Streaming prose updates are throttled to at most one render every `64ms`; historical rows are not re-rendered for each delta. When the reader scrolls away from the bottom, generation no longer forces them back down.

---

## Historical Delivery Plan

- **Phase 1 — Foundation & Ultra-Fast Shelf (Completed)**
  - [x] Repository scaffold (`go.mod` with `egoist/mygo v0.10.0` + `modernc.org/sqlite`, `CGO_ENABLED=0`)
  - [x] `internal/card`: Multi-goroutine PNG (`tEXt`/`zTXt`/`iTXt` `ccv3`/`chara`), JSON (V1/V2/V3 + standalone worldbook/preset classifier) & `.charx` parser & incremental scanner
  - [x] `internal/store`: Pure-Go SQLite WAL schema (card index cache, isolated chat sessions/turns, session & message variable store, worldbook timed effects, FTS5 memory store)
  - [x] `internal/gateway`: Dual-protocol SSE LLM streaming (`/v1/chat/completions`, `/v1/responses` bridge, `/v1beta`)
  - [x] `cmd/pi-tavern` + `internal/webui`: Dual-mode launcher (MyGo native WebView window + `--web` HTTP/LAN mode) with Codex/CC three-pane workbench UI

- **Phase 2 — Agent Loop & 1:1 Upstream WorldInfo / Macros (Completed)**
  - [x] `internal/worldinfo`: 1:1 SillyTavern WorldInfo matcher (regex keys, secondary `selectiveLogic` AND/NOT keys, `sticky`/`cooldown`/`delay` timed effects, recursion guard, static top-pinning + dynamic tail injection)
  - [x] `internal/macros`: 1:1 SillyTavern macros & `regex_scripts` engine (deterministic `{{pick}}`, `{{roll}}`, `getvar`/`setvar`/`addvar`, placement & depth scoping, `cleanTurnForPrompt`)
  - [x] `internal/agent`: Full streaming Agent loop + raw prompt-pipeline endpoint (`/api/agent/generate-raw`) with `card_lore`, `update_vars`, and `memory_store`

- **Phase 3 — 1:1 TavernHelper, EJS & MVU Sandbox (Completed)**
  - [x] `internal/lorevm`: Official `ejs.js` + `lodash` embedded via `go:embed` in `goja` (`async: true`, `_with: true`), `[InitVar]` YAML/JSON initializer, and `<UpdateVariable>` MVU operator engine
  - [x] Embedded local vendor runtime (`/vendor/*`: `lodash`, `jQuery`, `showdown`, `Vue`, `Zod` v3/v4 shim, `YAML`) across canvas, inline tail widgets, and background script host frames
  - [x] Full `window.TavernHelper`, `window.Mvu`, and `window.SillyTavern` host bridge (`getAllVariables`, message-scoped variable sync, cross-frame event relay, `vh` -> `--TH-viewport-height` rewrite, offscreen `#send_textarea`/`#send_but` proxy)
