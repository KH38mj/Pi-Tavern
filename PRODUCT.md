# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Stack

Go 1.27 single-binary (`egoist/mygo` system WebView2 desktop shell + `--web` LAN browser mode) + pure-Go SQLite (`modernc.org/sqlite`) + embedded Vite/React/TypeScript frontend (`@tanstack/react-virtual` + Web Worker regex pipeline + sandboxed iframe sleeper).

## Users

- Primary: Roleplay & interactive fiction enthusiasts running SillyTavern character cards (`PNG ccv3/chara`, V1/V2/V3 JSON, worldbooks, MVU/EJS game cards) primarily in dark/low-light late-night desktop sessions for long-form immersive reading and campaigning, with occasional LAN mobile continuation.
- Secondary: Open-source contributors and GitHub visitors evaluating a fast, zero-Node-bloat single-binary replacement for legacy SillyTavern.

## Product Purpose

Deliver an instant-launch, 120fps zero-lag Agent-native Tavern that imports any era of SillyTavern character cards and worldbooks while keeping conversations, SQLite storage, and long-term memories 100% physically isolated in its own data directory.

## Positioning

- **0.24s cold scan for 850+ PNG/JSON cards & 1.5ms SQLite shelf reads** (seek-past-IDAT zero-pixel-decode header extraction vs. legacy single-threaded Node scanning).
- **120Hz virtualized story stream with sleeping historical iframes** (at most the latest 1–2 interactive HTML status cards stay live; older turns freeze into lightweight summary strips, eliminating 100-iframe DOM lag).
- **Agent-native dual-track worldbook & structured HUD** (constant lore pinned at prefix token-0 for ~98% prompt cache hit rate; dynamic lore and MVU state updates handled via structured Agent tools rather than fragile regex tags).

## Operating Context

- Used predominantly at night on desktop monitors in low ambient light: glare-free surfaces, comfortable long-reading typography (65–75ch measure), and strong character portrait presence matter most.
- Users curate hundreds of heterogeneous character cards (`.png` / `.json`), standalone worldbooks, alternate greetings (`first_mes` / `alternate_greetings`), and custom `{{user}}` personas.

## Capabilities and Constraints

- Single self-contained executable (`CGO_ENABLED=0`), zero personal paths or secrets hardcoded; GitHub open-source ready.
- Must render character card portraits crisp and uncropped/art-respecting, support multi-greeting switching, inspect active lore/variables without cluttering the story column, and host card-authored HTML panels safely inside isolated iframes.

## Brand Commitments

- **Tactile collector's artifact / card-binder & darkroom craft**: The interface should feel like a physical collector's card case, archival folio, or analog darkroom viewer—warm tactile materiality and unmistakable craft rather than generic AI dark-purple SaaS dashboards.
