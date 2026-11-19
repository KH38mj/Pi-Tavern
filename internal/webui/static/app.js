// Pi-Tavern · Cue Desk & Prompt Book Client Runtime
(() => {
  const ROW_PITCH = 74; // 68px slip height + 6px vertical rhythm
  const OVERSCAN = 5;

  const RIBBONS = [
    "#d9822b",
    "#c4514b",
    "#4d9387",
    "#c7983c",
    "#6e84b3",
    "#a96888",
    "#789461",
  ];

  const state = {
    allCards: [],
    filteredCards: [],
    activeFilter: "all",
    query: "",
    selectedId: null,
    selectedDetail: null,
    greetingIndex: 0,
    localTurns: [],
  };

  const els = {
    desk: document.getElementById("cueDesk"),
    shelfTally: document.getElementById("shelfTally"),
    dirInput: document.getElementById("dirInput"),
    scanBtn: document.getElementById("scanBtn"),
    searchInput: document.getElementById("searchInput"),
    benchStrip: document.getElementById("benchStrip"),
    filterStrip: document.getElementById("filterStrip"),
    virtualShelf: document.getElementById("virtualShelf"),
    virtualSpacer: document.getElementById("virtualSpacer"),
    playbillTitle: document.getElementById("playbillTitle"),
    playbillSub: document.getElementById("playbillSub"),
    routeRail: document.getElementById("routeRail"),
    scriptColumn: document.getElementById("scriptColumn"),
    promptInput: document.getElementById("promptInput"),
    sendCueBtn: document.getElementById("sendCueBtn"),
    portraitMount: document.getElementById("portraitMount"),
    dialSpec: document.getElementById("dialSpec"),
    dialLore: document.getElementById("dialLore"),
    dialGreetings: document.getElementById("dialGreetings"),
    dialSandbox: document.getElementById("dialSandbox"),
    synopsisBox: document.getElementById("synopsisBox"),
  };

  function hashRibbon(name) {
    let h = 2166136261;
    const str = String(name || "");
    for (let i = 0; i < str.length; i++) {
      h ^= str.charCodeAt(i);
      h = Math.imul(h, 16777619);
    }
    return RIBBONS[Math.abs(h) % RIBBONS.length];
  }

  function escapeHTML(str) {
    return String(str || "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function applyFilters() {
    const q = state.query.trim().toLowerCase();
    const f = state.activeFilter;
    state.filteredCards = state.allCards.filter((c) => {
      if (f === "lore" && !c.hasWorldbook && !c.externalWorld) return false;
      if (f === "ejs" && !c.hasEjs) return false;
      if (f === "mvu" && !c.hasMvu) return false;
      if (f === "html" && !c.hasRegexHtml) return false;
      if (!q) return true;
      const hay = `${c.name || ""} ${c.creator || ""} ${(c.tags || []).join(" ")}`.toLowerCase();
      return hay.includes(q);
    });
    els.shelfTally.textContent = `${state.filteredCards.length} / ${state.allCards.length}`;
    renderVirtualShelf();
  }

  function renderVirtualShelf() {
    const total = state.filteredCards.length;
    els.virtualSpacer.style.height = `${Math.max(total * ROW_PITCH + 12, 80)}px`;

    if (total === 0) {
      els.virtualSpacer.innerHTML =
        `<div style="padding:24px 16px;font-size:12px;color:var(--ink-muted)">` +
        `卡匣尚空：在上方填入角色卡目录点击「并发入匣」，0.2 秒即可挂载整套收藏。</div>`;
      return;
    }

    const scrollTop = els.virtualShelf.scrollTop;
    const viewH = els.virtualShelf.clientHeight || 640;
    const startIdx = Math.max(0, Math.floor(scrollTop / ROW_PITCH) - OVERSCAN);
    const endIdx = Math.min(total, Math.ceil((scrollTop + viewH) / ROW_PITCH) + OVERSCAN);

    const frag = [];
    for (let i = startIdx; i < endIdx; i++) {
      const c = state.filteredCards[i];
      const top = 6 + i * ROW_PITCH;
      const ribbon = hashRibbon(c.name);
      const isPng = String(c.filePath || "").toLowerCase().endsWith(".png");
      const selected = c.id === state.selectedId ? " selected" : "";
      const initial = escapeHTML((c.name || "?").trim().slice(0, 1));

      const media = isPng
        ? `<img class="slip-thumb" loading="lazy" decoding="async" src="/api/cards/avatar?id=${encodeURIComponent(c.id)}" alt="" />`
        : `<div class="slip-monogram">${initial}</div>`;

      const badges = [];
      badges.push(`<span class="flag-chip">${escapeHTML(c.spec || "card")}</span>`);
      if (c.hasWorldbook || c.externalWorld) {
        badges.push(`<span class="flag-chip accent">WB:${c.loreEntryCount || "外链"}</span>`);
      }
      if (c.hasMvu) badges.push(`<span class="flag-chip accent">MVU</span>`);
      if (c.hasEjs) badges.push(`<span class="flag-chip">EJS</span>`);
      if (c.hasRegexHtml) badges.push(`<span class="flag-chip">HTML</span>`);

      frag.push(
        `<button type="button" class="cast-slip${selected}" data-id="${escapeHTML(c.id)}" ` +
          `style="top:${top}px;--slip-ribbon:${ribbon}">` +
          `<span class="slip-bookmark" aria-hidden="true"></span>` +
          media +
          `<div class="slip-meta">` +
            `<div class="slip-name">${escapeHTML(c.name || "未命名卡匣")}</div>` +
            `<div class="slip-flags">${badges.join("")}</div>` +
          `</div>` +
        `</button>`
      );
    }
    els.virtualSpacer.innerHTML = frag.join("");
  }

  async function selectCard(id) {
    if (!id) return;
    state.selectedId = id;
    state.greetingIndex = 0;
    state.localTurns = [];
    renderVirtualShelf();

    try {
      const res = await fetch(`/api/cards/detail?id=${encodeURIComponent(id)}`);
      if (!res.ok) return;
      const data = await res.json();
      state.selectedDetail = data;

      const ribbon = data.ribbonColor || hashRibbon(data.card?.summary?.name);
      els.desk.style.setProperty("--role-ribbon", ribbon);

      renderStage();
      renderLedger();
    } catch (err) {
      console.error("selectCard error", err);
    }
  }

  function renderStage() {
    const detail = state.selectedDetail;
    if (!detail || !detail.card) return;
    const sum = detail.card.summary;
    const greetings = detail.greetings || [];

    els.playbillTitle.textContent = sum.name || "未命名剧目";
    const metaParts = [
      `规格 ${sum.spec}`,
      sum.creator ? `作者 ${sum.creator}` : null,
      sum.externalWorld ? `关联网页世界书《${sum.externalWorld}》` : null,
    ].filter(Boolean);
    els.playbillSub.textContent = metaParts.join(" · ");

    if (greetings.length > 1) {
      els.routeRail.innerHTML = greetings
        .map((_, idx) => {
          const cls = idx === state.greetingIndex ? "route-node active" : "route-node";
          const code = String(idx + 1).padStart(2, "0");
          return `<button type="button" class="${cls}" data-gidx="${idx}">开局 ${code}</button>`;
        })
        .join("");
    } else {
      els.routeRail.innerHTML = `<span class="route-node active">单轨开局 01</span>`;
    }

    const openingRaw = greetings[state.greetingIndex] || "（该角色卡未内置开场白，可直接从下方场记舱发令开演）";
    const hasEmbeddedHtml = /<!doctype html|<html|<style|<div/i.test(openingRaw) || sum.hasRegexHtml;

    const entries = [];
    entries.push(
      `<article class="cue-entry">` +
        `<div class="cue-gutter">CUE 01<br/>OPEN</div>` +
        `<div>` +
          `<span class="cue-speaker">${escapeHTML(sum.name)}</span>` +
          `<div class="cue-prose">${escapeHTML(openingRaw)}</div>` +
          (hasEmbeddedHtml
            ? `<div class="sleeping-prop">` +
                `<span>检测到卡片内嵌前端面板 (${sum.regexCount || 1} 组规则) · 历史楼层自动休眠保帧已就绪</span>` +
                `<span>SANDBOX READY</span>` +
              `</div>`
            : "") +
        `</div>` +
      `</article>`
    );

    state.localTurns.forEach((turn, idx) => {
      const cueNo = String(idx + 2).padStart(2, "0");
      entries.push(
        `<article class="cue-entry">` +
          `<div class="cue-gutter">CUE ${cueNo}<br/>${turn.role === "user" ? "LEAD" : "CAST"}</div>` +
          `<div>` +
            `<span class="cue-speaker">${escapeHTML(turn.speaker)}</span>` +
            `<div class="cue-prose">${escapeHTML(turn.text)}</div>` +
          `</div>` +
        `</article>`
      );
    });

    els.scriptColumn.innerHTML = entries.join("");
  }

  function renderLedger() {
    const detail = state.selectedDetail;
    if (!detail || !detail.card) return;
    const sum = detail.card.summary;

    if (detail.hasPortrait) {
      els.portraitMount.innerHTML =
        `<img class="portrait-img" src="/api/cards/avatar?id=${encodeURIComponent(sum.id)}" alt="${escapeHTML(sum.name)}" />`;
    } else {
      els.portraitMount.innerHTML =
        `<div class="portrait-placeholder">JSON 纯文本卡匣 · 无内嵌 PNG 立绘</div>`;
    }

    els.dialSpec.textContent = sum.spec || "v2";
    els.dialLore.textContent = sum.hasWorldbook
      ? `${sum.loreEntryCount} 词条`
      : sum.externalWorld
      ? `外链《${sum.externalWorld}》`
      : "无常驻词条";
    els.dialGreetings.textContent = `${Math.max(1, (detail.greetings || []).length)} 条轨道`;

    const engines = [];
    if (sum.hasMvu) engines.push("MVU");
    if (sum.hasEjs) engines.push("EJS");
    if (sum.hasTavernHelper) engines.push("Helper");
    if (sum.hasRegexHtml) engines.push("Iframe");
    els.dialSandbox.textContent = engines.length ? engines.join("+") : "纯文本流";

    const desc = (detail.card.personality || detail.card.scenario || detail.card.description || "").trim();
    els.synopsisBox.textContent = desc
      ? desc.slice(0, 900) + (desc.length > 900 ? "\n…" : "")
      : "（卡内未填写公开场景摘要）";
  }

  async function loadShelf() {
    const t0 = performance.now();
    const res = await fetch("/api/cards");
    const data = await res.json();
    const ms = (performance.now() - t0).toFixed(1);
    state.allCards = data.cards || [];
    els.benchStrip.textContent = `SQLite 书架读取 ${state.allCards.length} 张 · ${ms} ms`;
    applyFilters();
    if (!state.selectedId && state.filteredCards.length > 0) {
      selectCard(state.filteredCards[0].id);
    }
  }

  async function triggerScan() {
    const dir = els.dirInput.value.trim();
    if (!dir) return;
    els.scanBtn.disabled = true;
    els.benchStrip.textContent = "正在多协程跳过 IDAT 像素块极速解析卡匣…";
    try {
      const res = await fetch("/api/cards/scan", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ dir }),
      });
      const data = await res.json();
      if (data.error) {
        els.benchStrip.textContent = `扫描异常: ${data.error}`;
      } else {
        await loadShelf();
        els.benchStrip.textContent =
          `扫描 ${data.stats.totalFiles} 文件 · 入匣 ${data.indexed} 张 · ${data.stats.durationMs.toFixed(1)} ms`;
      }
    } finally {
      els.scanBtn.disabled = false;
    }
  }

  // Event bindings
  els.virtualShelf.addEventListener("scroll", () => {
    window.requestAnimationFrame(renderVirtualShelf);
  }, { passive: true });

  els.virtualSpacer.addEventListener("click", (e) => {
    const btn = e.target.closest(".cast-slip");
    if (btn && btn.dataset.id) {
      selectCard(btn.dataset.id);
    }
  });

  els.routeRail.addEventListener("click", (e) => {
    const btn = e.target.closest(".route-node[data-gidx]");
    if (!btn) return;
    state.greetingIndex = Number(btn.dataset.gidx) || 0;
    renderStage();
  });

  els.filterStrip.addEventListener("click", (e) => {
    const pill = e.target.closest(".filter-pill");
    if (!pill) return;
    state.activeFilter = pill.dataset.filter || "all";
    els.filterStrip.querySelectorAll(".filter-pill").forEach((el) => {
      el.classList.toggle("active", el === pill);
    });
    els.virtualShelf.scrollTop = 0;
    applyFilters();
  });

  els.searchInput.addEventListener("input", () => {
    state.query = els.searchInput.value;
    els.virtualShelf.scrollTop = 0;
    applyFilters();
  });

  els.scanBtn.addEventListener("click", triggerScan);
  els.dirInput.addEventListener("keydown", (e) => {
    if (e.key === "Enter") triggerScan();
  });

  els.sendCueBtn.addEventListener("click", () => {
    const txt = els.promptInput.value.trim();
    if (!txt) return;
    state.localTurns.push({ role: "user", speaker: "PLAYER", text: txt });
    els.promptInput.value = "";
    renderStage();
  });

  window.addEventListener("resize", () => {
    window.requestAnimationFrame(renderVirtualShelf);
  });

  loadShelf();
})();
