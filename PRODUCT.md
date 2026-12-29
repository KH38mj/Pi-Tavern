# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

Current distribution: Go 1.27 single-binary (`egoist/mygo` system WebView2 desktop shell + `--web` LAN browser mode) + pure-Go SQLite (`modernc.org/sqlite`) + embedded native JavaScript ES modules in `internal/webui/static` (`message-renderer.js`, `message-virtual-list.js`, `sandbox-bridge.js`). `web/package.json` currently contains unused React/Vite/TanStack Virtual scaffolding; the shipped UI does not use that toolchain today.

The [approved runtime direction](docs/DECISIONS.md) keeps the lightweight direct path and adds a full distribution with its own versioned Node + Pi runtime. No user-installed Node or Pi should be required for the full distribution.

## Users

- Primary: Roleplay & interactive fiction enthusiasts running SillyTavern character cards (`PNG ccv3/chara`, V1/V2/V3 JSON, worldbooks, MVU/EJS game cards) primarily in dark/low-light late-night desktop sessions for long-form immersive reading and campaigning, with occasional LAN mobile continuation.
- Secondary: Open-source contributors and GitHub visitors evaluating a fast, self-contained alternative to legacy SillyTavern without global setup.

## Product Purpose

See [产品愿景 · Product vision](docs/VISION.md) for the player experience, authoring goals, and limits on Agent autonomy that guide product decisions.

Deliver an instant-launch, Agent-native Tavern that imports any era of SillyTavern character cards and worldbooks while keeping conversations, SQLite storage, and long-term memories 100% physically isolated in its own data directory. The UI aims for smooth long-form reading; 120Hz performance is a target to benchmark, not a currently verified guarantee.

## Positioning

- **0.24s cold scan for 850+ PNG/JSON cards & 1.5ms SQLite shelf reads** (seek-past-IDAT zero-pixel-decode header extraction vs. legacy single-threaded Node scanning).
- **Windowed story stream with sleeping historical iframes** (the shipped `message-virtual-list.js` mounts viewport-visible turns plus overscan; interactive HTML stays live only in the newest 1–2 turns, with older panels available to wake on demand. 120Hz performance still needs device benchmarking).
- **Agent-native dual-track worldbook & structured HUD** (constant lore pinned at prefix token-0 for ~98% prompt cache hit rate; dynamic lore and MVU state updates handled via structured Agent tools rather than fragile regex tags).

## Operating Context

- Used predominantly at night on desktop monitors in low ambient light: glare-free surfaces, comfortable long-reading typography (adaptive measure with manual reading controls), and strong character portrait presence matter most.
- Users curate hundreds of heterogeneous character cards (`.png` / `.json`), standalone worldbooks, alternate greetings (`first_mes` / `alternate_greetings`), and custom `{{user}}` personas.

## Capabilities and Constraints

- Single Go host executable (`CGO_ENABLED=0`), with separate runtime assets for the planned full distribution; zero personal paths or secrets hardcoded; GitHub open-source ready.
- Must render character card portraits crisp and uncropped/art-respecting, support multi-greeting switching, inspect active lore/variables without cluttering the story column, and host card-authored HTML panels safely inside isolated iframes.

## Brand Commitments

- **Tactile collector's artifact / card-binder & darkroom craft**: The interface should feel like a physical collector's card case, archival folio, or analog darkroom viewer—warm tactile materiality and unmistakable craft rather than generic AI dark-purple SaaS dashboards.
