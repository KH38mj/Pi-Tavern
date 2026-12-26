# Design System — Pi-Tavern

<!-- impeccable:design-system 1 · seed: c4f2e7e9 -->

## Visual World: Stage Manager's Prompt Book & Cue Desk

Pi-Tavern rejects generic AI dark-purple SaaS dashboards in favor of an **offstage theatrical cue desk and prompt book** crafted for low-glare late-night roleplay campaigns and tactile card collecting.

- **Seed & Provenance**: `c4f2e7e9` (`assigned` candidate 6), raised by `emigre-bitmap-specimen` (strict 1.333x type scale), `pop-culture-shelf-character-goods-catalog` (per-character deterministic ribbon accent `--role-ribbon`), and `wayfinding-cartography-signage-midnight-transit-diagram` (crisp multi-greeting route rail).

## Palette & Materials

| Token | Value | Role |
| :--- | :--- | :--- |
| `--desk-walnut` | `#121110` | Matte black-walnut desk ground & sunken wells |
| `--wing-cloth` | `#181614` | Bookcloth-bound left cast drawer & right ledger wing |
| `--sheet-slate` | `#1f1c19` | Low-glare warm slate script paper for long reading |
| `--sheet-elevated` | `#27231f` | Active slip & raised control face |
| `--ink-primary` | `#ece3d4` | Primary script & UI ink (high contrast, zero glare) |
| `--ink-secondary` | `#b4a796` | Warm parchment metadata ink (≥ 5.4:1 on walnut) |
| `--ink-muted` | `#a09383` | Gutter callout & telemetry ink (≥ 4.5:1 WCAG 2.2 AA minimum) |
| `--cue-amber` | `#d9822b` | Primary stage-manager worklamp action accent |
| `--verdigris-ok` | `#529e8e` | Cache-window & healthy engine indicator |
| `--role-ribbon` | Dynamic (7-hue theatrical set) | Deterministic per-character top desk rule, lamp dot & active slip edge |

## Typography & Hierarchy (1.333x Perfect Fourth)

- **UI & Controls (`--font-ui`)**: `"Segoe UI Variable Text", "PingFang SC", system-ui, sans-serif`
- **Script Prose (`--font-script`)**: `"Source Han Serif SC", "Noto Serif CJK SC", "Songti SC", Georgia, serif` with defaults of `16px`, `1.78` line-height and `16px` between paragraphs. The reading popover adjusts all three live.
- **Telemetry & Cue Gutter (`--font-mono`)**: `"Cascadia Mono", "JetBrains Mono", monospace` with `font-variant-numeric: tabular-nums`.
- **Scale Steps**: `12px` (`--text-xs`) · `16px` (`--text-base`) · `22px` (`--text-lg`) · `32px` (`--text-xl`). No clustered 11/12/14px steps; no eyebrow kickers above headings; custom `1.5px` stroke SVG icons only (zero emoji-as-icons).

## Spatial Topology & Performance Rules

1. **Left Wing (`308px`) — Virtualized Cast Call Drawer**: Fixed `74px` row pitch virtual scroller (`contain: strict`) rendering only viewport-visible slips + 5-row overscan, supporting 850+ PNG/JSON cards at 120Hz with lazy-decoded portraits.
2. **Center Stage (`minmax(0, 1fr)`, adaptive script column, up to 960px on auto)**: Playbill header with multi-greeting route nodes (`开局 01..N`), left `CUE` callout gutter, sleeping HTML sandbox indicators, and pinned offstage prompt dock. The composer tracks the script column. Readers can set prose and inline panel widths independently (40–100% of available space, minimum 280px or the available width on smaller screens).
3. **Right Wing (`316px`, collapses below `1120px`) — Cue & Prop Ledger**: Uncropped `3:4` character portrait frame, 2-column tabular telemetry dials (`2,049 tok` prefix window, spec, dual-track lore count, detected legacy engines), and scrollable synopsis well.
