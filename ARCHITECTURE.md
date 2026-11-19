# Pi-Tavern Architecture & Roadmap

## Core Invariants

1. **100% Physical Storage Isolation**:
   All runtime databases (`pi-tavern.db` in SQLite WAL mode), sessions, character state trees (`stat_data`), and long-term FTS5 memories live exclusively inside `./data` (or `--data-dir`), with zero coupling to external agent installations or card source folders. Card directories are mounted **read-only**.
2. **Prefix-Cache Supremacy**:
   - Token-0 (`systemInstruction` + tool declarations + constant `constant=true` worldbook entries) is byte-identical across turns.
   - Dynamic timestamps are stripped from system headers.
   - Memory sweep (`ctx_reduce` / compaction) is deferred until idle time exceeds `cache_ttl` (default `1h`).
3. **120Hz UI Guarantee**:
   - Chat history uses viewport virtualization (`@tanstack/react-virtual`).
   - Active `<iframe srcdoc>` panels are capped at the newest `2` turns; historical panels collapse into zero-JS static summaries with click-to-hydrate.
   - Streaming tokens render into an isolated `<StreamingTurn>` component throttled to `requestAnimationFrame` without re-rendering historical turns.

---

## Phased Delivery Plan

- **Phase 1 — Foundation & Ultra-Fast Shelf (Current)**
  - [x] Repository scaffold (`go.mod` with `egoist/mygo v0.10.0` + `modernc.org/sqlite`, `CGO_ENABLED=0`)
  - [x] `internal/card`: Multi-goroutine PNG (`tEXt`/`zTXt`/`iTXt` `ccv3`/`chara`) & JSON (V1/V2/V3 + standalone worldbook/preset classifier) parser & incremental scanner
  - [x] `internal/store`: Pure-Go SQLite WAL schema (card index cache, isolated chat sessions/turns, session variable store, FTS5 memory store)
  - [x] `internal/gateway`: Reversible prefix-free stream codec + Gemini `/v1beta` & OpenAI-compatible streaming client skeleton
  - [x] `cmd/pi-tavern` + `internal/webui`: Dual-mode launcher (MyGo native WebView window + `--web` HTTP/LAN mode) with initial 120Hz virtualized UI shell

- **Phase 2 — Agent Loop & Dual-Track Worldbook**
  - [ ] Full streaming Agent loop (`card_lore` on-demand worldbook retrieval, `card_state` structured HUD, `ctx_search` / `ctx_memory` FTS5 long-term recall)
  - [ ] World Info matcher (regex keys, secondary AND/NOT keys, recursion guard, `extensions.world` auto-linking)

- **Phase 3 — Legacy Card Sandbox (`regex_scripts` + `EJS` + `MVU`)**
  - [ ] Web Worker `regex_scripts` pipeline (`markdownOnly` display transform + `promptOnly` history trimmer)
  - [ ] Sandboxed `<iframe srcdoc>` bridge (`triggerSlash`, `getVariables`, `updateVariablesWith`, `eventOn/Emit`, `generate` sub-LLM)
  - [ ] Isolated V8 worker execution for `EJS (<%_ _%>)` templates and `registerMvuSchema` Zod state machines
