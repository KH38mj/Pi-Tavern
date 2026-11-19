# Pi-Tavern

**A blazing-fast, single-binary Agent Tavern for Character Cards (CCv1 / CCv2 / CCv3) — zero Electron bloat, zero regex-format rot, 98% KV-cache friendly.**

Built with **Go + [MyGo](https://github.com/egoist/mygo)** (system WebView2 / WKWebView / WebKitGTK + optional LAN browser mode) and a **120Hz virtualized frontend**.

---

## Why Pi-Tavern?

Traditional tavern frontends suffer from four structural bottlenecks:
1. **DOM & Iframe Explosion**: Keeping 100+ live `<iframe>` status bars and unvirtualized chat nodes in memory drops scrolling to single-digit FPS.
2. **Main-Thread Regex Thrashing**: Running dozens of global/card regexes on every streaming token freezes input and scrolling.
3. **KV-Cache Destruction**: Injecting keyword-triggered World Info into dynamic message depths invalidates prefix caches every turn.
4. **Format Rot (`<UpdateVariable>` / `tableEdit`)**: Forcing the narrative model to hand-write brittle nested XML/JSON state patches at the end of prose causes constant broken UI panels.

**Pi-Tavern** replaces that legacy stack with an Agent-native architecture:
- **Single ~10 MB Pure-Go Binary (`CGO_ENABLED=0`)**: Powered by `egoist/mygo` & `modernc.org/sqlite`. Launches in `<200ms`, scans 800+ multi-megabyte PNG cards in `<100ms` via worker goroutines, and also serves a LAN web endpoint for mobile browsers.
- **120Hz Virtualized Chat + Automatic Iframe Hibernation**: Only visible messages mount; only the latest 1–2 interactive HTML/iframe panels stay live while older turns hibernate into lightweight snapshots (click to wake).
- **98% Prefix-Cache Preservation**: Constant lore stays anchored at Token-0; dynamic lore is exposed as on-demand Agent tools (`card_lore`) + tail-window alignment; memory compaction respects upstream cache TTL (`1h`).
- **Full-Era Card Compatibility**:
  - **CCv1 / CCv2 / CCv3** `.png` (`tEXt` / `zTXt` / `iTXt`), `.json`, `.charx`, plus external `extensions.world` worldbooks;
  - Card-embedded **`regex_scripts`** (`markdownOnly` sandboxed `<iframe srcdoc>` bridge + `promptOnly` context trimmer);
  - **Agent-decoupled State & Legacy MVU/EJS Sandbox**: Prose generation stays pure while state updates run through structured tool calls and an isolated V8 worker sandbox (`tavern_helper` / `TavernHelper_scripts` / `EJS`).

---

## Project Layout

```text
Pi-Tavern/
├── cmd/pi-tavern/       # Single-binary entrypoint (--headless LAN server or native MyGo desktop window)
├── internal/
│   ├── card/            # Concurrent PNG/JSON/CHARX card & worldbook parser + fast directory scanner
│   ├── store/           # Pure-Go SQLite (WAL) store: card index, isolated sessions, FTS5 memory, session vars
│   ├── gateway/         # Prefix-cache-aligned LLM streaming pipeline & reversible stream codec
│   ├── agent/           # Agent tool loop (card_lore, card_state, ctx_search, ctx_memory)
│   └── webui/           # Embedded frontend static assets + HTTP/SSE API server
└── web/                 # Vite + React 19 + @tanstack/react-virtual 120Hz frontend
```

## Quick Start (Development)

```bash
# Run unit tests across all Go packages
go test ./... -v

# Build standalone executable (pure Go, no cgo required)
go build -o bin/pi-tavern.exe ./cmd/pi-tavern

# Launch native desktop window (or pass --web :4329 for browser/LAN mode)
./bin/pi-tavern.exe
```

## License

MIT
