# 自主召回提案（W9）独立评审

> **评审性质**：纯文档评审，不改程序、不启动付费实验、不触发发布，也不替维护者决定产品优先级或 W8/W9 排期顺序。
> **代码基线**：公开主线 `be62eab`（对照提案 [docs/AGENTIC_RECALL.md](AGENTIC_RECALL.md) 基线 `4881c13`，以及 [记忆与上下文](MEMORY_CONTEXT.md)、[回合语义](SESSION_LIFECYCLE.md)、[安全模型](SECURITY_MODEL.md)）。
> **阅读约定**：文中明确区分 **【现状】**（当前源码可验证的事实）与 **【建议方案】**（仅作实验或后续立项参考，未经维护者批准不落地）。

---

## 问题 1：双路径在候选、权限、缩减与提交的关键文件与函数

对照 [MEMORY_CONTEXT.md](MEMORY_CONTEXT.md)、[SESSION_LIFECYCLE.md](SESSION_LIFECYCLE.md) 与 [SECURITY_MODEL.md](SECURITY_MODEL.md)，直连 HTTP 与随包 Pi RPC 共用前置的回合上下文组装与后置的事务提交，仅在模型执行与出站拦截阶段分叉。

### 1.1 四阶段源码依据总表（现状）

| 阶段 | 共用宿主逻辑 | 直连 HTTP 路径 | 随包 Pi RPC 路径 |
|---|---|---|---|
| **入口与请求接收** | `internal/webui/server.go`：`POST /api/chat/stream`（解析 `strictView`/`present`/`catchupScope`，校验 `opts.Operator.Allows(r)`，写入用户楼后调用 `eng.RunTurnWithThinking`） | `internal/agent/catchup.go`：`Engine.RunTurnWithThinking` → `internal/agent/engine.go`：`Engine.runPlannedTurn` | 同左，在 `internal/agent/engine.go`：`Engine.UsePiRPC(cfg)` 为真时进入 `internal/agent/pi_rpc_runner.go`：`Engine.runTurnViaPiRPC` |
| **1. 决定候选与组装上下文** | • 读当前会话可见楼层与活跃候选：`internal/store/sqlite.go`：`Store.ListTurns`<br>• 连续章节前缀与二级提要：`internal/store/chapters.go`：`SelectChapterPrefix`、`internal/agent/digest_prefix.go`：`projectDigestPrefix`<br>• 世界书扫描：`internal/worldinfo/worldinfo.go`：`worldinfo.CheckWorldInfo`（`engine.go:570`）<br>• 常驻前缀与 `<agent_tools_guide>`：`internal/agent/engine.go`：`buildStableSystemPromptWithWorkspace`（`engine.go:1857-1925`）<br>• 声明式钩子注入：`internal/agent/declarative_hooks.go`：`loadCardWorkspaceHooks`、`evaluatePreSendHooks`（区分 `TailRequired`/`TailOptional` 并透传 `StrictView`）<br>• 远古原文闪回：`internal/agent/magic_context.go`：`BuildColdFlashbackTail`（`engine.go:830`）<br>• 长期记忆自动预取（最多 5 条）：`internal/store/sqlite.go`：`SearchMemoriesVisibleExcludingTurn`（`engine.go:854`）<br>• 严格视角冻结快照：`internal/agent/world_view.go`：`prepareStrictTurnView`、`formatWorldViewBlock`（`engine.go:357-363`） | • 组装 `msgs`（系统段 + 热历史 + `budgetTail` 系统尾注 + 最新用户楼），应用 `applyDepthInjections`、`applyPresetPostEntries`、`preset_request_script` 与 `runPresetTavernHelperHooks`（`engine.go:920-1179`） | • `runTurnViaPiRPC` 将 `msgs` 转为 `pirpc.TurnRequest`（`SystemPrompt` + `HistoryMessages` + `UserMessage` + `TailContext`），跳过 `budgetTail` 系统消息，由桥扩展追加到最新用户消息尾部<br>• `internal/pirpc/client.go`：`Client.RunTurn` 先执行 `new_session` 清空 Pi 内部转录，并向随包 Pi 发送 `set_auto_compaction(false)` / `set_auto_retry(false)`（`client.go:1582-1617`）<br>• `internal/pirpc/bridge_ext.go`：`before_agent_start` 拉取 `/turn-context` 覆盖 `systemPrompt`；`context` 钩子注入权威历史与 `tailContext`（严格视角下仅保留当前用户楼与白名单工具对，`bridge_ext.go:486-560`） |
| **2. 过滤权限（声明与执行前双验）** | • 统一工具契约与严格视角白名单：`internal/toolcontract/contract.go`：`CanonicalSpecs`、`StrictViewSpecs`、`StrictViewToolNames`、`ValidateStrictViewToolCall`<br>• 回合事务授权与幂等：`internal/store/turn_transaction.go`：`BeginTurnTransaction`、`AuthorizeTurnToolCall`、`CompleteTurnToolCall`<br>• 统一工具入口与严格视角硬隔离：`internal/agent/turn_tx.go`：`Engine.executeTool`（先跑 `ValidateStrictViewToolCall` + `strictView.verify` + `checkTurnApproval`，再分流到 `executeStrictRetrievalTool` 或 `executeToolInner`）<br>• 严格视角独立只读执行：`internal/agent/world_view.go`：`Engine.executeStrictRetrievalTool`、`executeStrictRecallHistoryTool`（仅允许 `card_lore`、`recall_history`、`memory_store(action="search")`，拒绝动态模板 `hasUnprojectedTemplateSyntax` 与无 `Audience` 来源） | • 工具声明过滤：`internal/agent/world_view.go`：`activeOpenAIToolDefs`（`strictView` 下返回 `nil` 或 `StrictViewOpenAIToolDefs()`）<br>• 发送前复核世界锚点：`strictView.verify`（`engine.go:1238`）<br>• 返回后拦截越权工具调用：`if strictView != nil && len(strictView.allowedTools) == 0 && len(calls) > 0`（`engine.go:1280`）<br>• 每次工具执行前再验 `strictView.verify`（`engine.go:1330`） | • 启动前校验：`Client.RunTurn` 调 `validateStrictView` 并拒绝带扩展或 MCP 的严格视角 worker（`client.go:1560-1579`）<br>• 声明层：`bridge_ext.go` 在 `before_agent_start` 调 `pi.setActiveTools(strictAllowedSet)` 并清空 `approvedSkillIds`；`before_provider_request` 调 `/strict-verify` 并用 `filterStrictToolsOnTarget` 清洗所有协议载荷的 `tools`/`functionDeclarations`，失败即 `extensionCtx.abort()`（`bridge_ext.go:364-409`）<br>• 执行前：`tool_call` 钩子先本地拒非白名单工具，再请求 Go 桥 `/tool/approval`（`internal/pirpc/worker.go`：`rpcBridgeRef.handleToolApproval`），Go 侧再验 `ValidateStrictViewToolCall` 与资源撤销快照；最终仍回调 `Engine.executeTool` |
| **3. 缩减上下文与预算守卫** | • 估算与超限判定：`internal/contextbudget/budget.go`：`Measure`（每 3 字节≈1 token，扣除回复预留、工具续轮预留 512/窗口八分之一、余量 max(128, 5%)）、`Estimate.Exceeded`<br>• 局部缩减状态机：`internal/agent/context_budget.go`：`optionalTail.next`（本地超限依次移除：可选声明式钩子并通过 `internal/agent/declarative_hooks.go`：`hookEvalResult.dropOptionalAppliedRules` 同步撤回已应用规则记录 → 远古闪回 → 从末尾逐条删自动记忆召回 → 仅留必需尾注；上游超窗若授权 `ContextRetry` 则一步退回 `tail.required` 重试一次）、`optionalTail.shrink`、`Engine.canReduce`<br>• 授权追赶归档：`internal/contextbudget/catchup.go`：`PlanCatchup`、`internal/agent/catchup.go`：`RunTurnWithThinking`（仅在本地发送前拒绝且有 `CatchupApproval` 时按批次归档） | • 每次出站 HTTP 前调 `internal/agent/context_budget.go`：`checkPayload`（分别位于 `streamOpenAIOnce`、`streamOpenAIResponsesOnce`、`streamGeminiOnce`，`engine.go:2533/2883/3115`）<br>• 仅当 `step == 0 && !sentOutput` 时允许 `reduce(callErr)` 循环重试（`engine.go:1259`）；工具续轮步骤（`step > 0`）超窗或超预算直接中止，不重试 | • `bridge_ext.go` 在 `before_provider_request` 的 `finally` 中向 Go 桥 `/budget` 上报序列化后的最终载荷字节数（覆盖首轮与所有工具续轮）；`internal/pirpc/worker.go`：`rpcBridgeRef.handleBudget` 判定超限即返回 `allow: false`，桥扩展显式调用 `extensionCtx.abort()`（`bridge_ext.go:460-478`）<br>• `Client.RunTurn` 仅当 `safe`（尚未输出正文、无 thinking、仅 1 次估算、且为随包隔离 Pi）时返回可缩减错误 `ErrLocal`/`ErrProvider`，由 `runPlannedTurn`（`engine.go:1135`）驱动 `reduce(err)` 重跑 |
| **4. 提交结果与失败回滚** | • 资源撤销终检：`checkTurnApproval(txCtx)`（`engine.go:1360`）<br>• 原子提交：`internal/store/turn_commit.go`：`Store.CommitTurnTransaction`（校验 `turn_transactions` 状态、`sessions.state_revision` 防并发冲突、检查无 `running` 工具调用或 `pending` 外部副作用，同事务写入助手楼、世界命令、消息页、`memory_save`/`memory_forget` 暂存操作与故事提交记录）<br>• 异常/取消回滚：defer 中 `Store.RevokeTurnTransaction`（`engine.go:693-697`）丢弃所有未提交暂存变更，保留已保存的用户楼或重生成原楼<br>• 账本记录：`internal/agent/metering.go` 与 `internal/store/usage.go`（按 `session + run + attempt + purpose` 记录 `main`/`tool`/`rollup`/`raw`） | • `for step := 0; step < 4; step++` 结束后进入共用提交路径；任一步出错直接 `return callErr` 触发 defer 撤销事务 | • `Client.RunTurn` 等待 `agent_settled` 或取消（取消时发送 `abort` 并在超时后销毁该 worker）；`finalizeRunResult` 拒绝将中断流当成功；出错返回后同样触发 defer 撤销事务 |

### 1.2 评审发现的关键现状差异（现状 vs. 建议方案）

以下三项观察来自源码实查，后续实验设计须予以保留，但**不预设在当前阶段直接修改生产逻辑**：

1. **`deferredTitles` 提前暴露未加载词条标题**：
   - **【现状】** `buildStableSystemPromptWithWorkspace`（`internal/agent/engine.go:1857-1912`）会在常驻世界书超出 `ConstantLoreMaxChars`（默认 24000 字符）时，将前 10 条被延后词条的 `Comment` 标题拼接进 `<agent_tools_guide>`（“大型设定如：……已转入按需检索库”）。
   - **【影响与建议方案】** 在对照实验中，若某条被延后词条的标题本身包含关键实体/线索，会替模型完成第一步“发现线索”，使 C/D 组失去公平性；建议在实验控制点中支持中性 `<agent_tools_guide>`（只告知存在可检索词条及数量，不列标题）。
2. **正式聊天入口未接入 `AllowRetrieval`**：
   - **【现状】** `agent.TurnView` 已定义 `AllowRetrieval bool`（`internal/agent/world_view.go:24-28`），且直连与随包 Pi 的严格视角只读白名单执行链已在 Go 单测（`internal/agent/strict_view_allowlist_test.go`、`internal/pirpc/strict_view_allowlist_test.go`）中落地；但 `POST /api/chat/stream`（`internal/webui/server.go:1114-1145`）目前只解析 `strictView` 与 `present`，构造 `agent.TurnView` 时未传入 `AllowRetrieval`（恒为 `false`）。
   - **【影响与建议方案】** 现状下无法仅凭 `POST /api/chat/stream` 在严格视角下开启白名单只读检索；但这**不意味着必须先改生产 API**——详见问题 3 的分层评估（优先在 Go 隔离测试夹具中直接通过 `agent.WithTurnView` 验证机制，仅当维护者确认需要经 HTTP 入口实测时，再评估受 `opts.Operator.Allows(r)` 门控的实验/测试控制点）。
3. **直连循环上限与随包 Pi 步数上限不对称**：
   - **【现状】** 直连 HTTP 在 `internal/agent/engine.go:1181` 硬编码 `for step := 0; step < 4; step++`（即 1 次首包 + 最多 3 次工具续轮；若第 4 步模型仍返回 `tool_calls` 而未产出正文，会直接退出循环并落入空正文兜底）。随包 Pi RPC 侧在 `internal/pirpc/client.go`、`worker.go` 与 `bridge_ext.go` 中**没有宿主侧工具续轮次数硬上限**，仅依赖 `/budget` 字节上限与上下文取消。
   - **【影响与建议方案】** 两条路径的工具续轮上限不一致会导致双路径对照失真，且 Pi 路径在真实模型死循环查档时缺少最坏请求数硬边界。建议实验前在实验守卫（或隔离测试控制点）中对双路径对齐同一最大步数 $S_{\max}$，并在回合内监控单步与累计工具输出长度。

---

## 问题 2：四组可运行性、防泄题与“预取 vs. 自主检索”归因

### 2.1 A/B/C/D 四组今天能否直接运行（现状）

| 实验组 | 普通模式（直连 & 随包 Pi） | 严格视角模式（直连 & 随包 Pi） | 具体耦合点（源码位置） |
|---|---|---|---|
| **A 关键词** | **不能零耦合直接运行** | **不适用**（严格视角不注入关键词世界书，只用 `<world_view>`） | `runPlannedTurn` 中：<br>1. `useTools` 对非草稿或有世界书的卡恒为 `true`（`engine.go:656`），无法仅靠设置关闭工具声明；<br>2. 虽可通过 `MagicContextEnabled=false`（令 `coldCutIdx=0`）与空记忆表绕过自动闪回和自动记忆预取，但 `<agent_tools_guide>` 仍会被 `buildStableSystemPromptWithWorkspace` 固定写入系统段（`engine.go:1907-1921`）。 |
| **B 当前版** | **今天可直接运行**（双路径均走 `POST /api/chat/stream`） | **部分可直接运行**：<br>• 严格视角无工具基线可直接走 `POST /api/chat/stream`；<br>• 严格视角带只读检索（`AllowRetrieval=true`）目前仅能走 Go 进程内 `agent.WithTurnView`，不能直接走 `POST /api/chat/stream` | `internal/webui/server.go:1141-1144` 未把 `AllowRetrieval` 传入 `agent.TurnView`。 |
| **C 自主查阅** | **不能零耦合直接运行** | **Go 进程内可运行核心子集**（`Strict=true, AllowRetrieval=true` 本身已天然关闭关键词扫描、自动闪回、自动记忆预取和 `<agent_tools_guide>`，仅留 `<world_view>` + 3 个只读检索工具；但不含工作区三工具） | 普通模式下以下四处无独立开关：<br>1. `worldinfo.CheckWorldInfo` 无条件扫描关键词词条（`engine.go:570`）；<br>2. `BuildColdFlashbackTail` 在 `coldCutIdx > 0` 时无条件执行（`engine.go:820-848`）；<br>3. `SearchMemoriesVisibleExcludingTurn(..., 5)` 在正式非草稿非严格视角下无条件执行（`engine.go:851-887`）；<br>4. `<agent_tools_guide>` 固定附带最多 10 条 `deferredTitles`（`engine.go:1908-1910`）。 |
| **D 自主＋提醒** | **不能直接运行** | **不能直接运行** | 除上述 C 组全部耦合点外，宿主当前没有“按当前可见状态生成单条不含答案的短线索”模块。 |

> **说明**：不把“改写提示词禁止模型看某段”、“删掉硬约束”或“把卡塞进 `scratch` 会话（会切换为 `buildScratchSystemPrompt` 模板）”算作等价实验组，以免破坏单变量对照。

### 2.2 如何防止摘要、目录、旧工具结果与缓存泄题

| 潜在泄题面 | 现状风险 | 防泄题设计（建议方案） | 自动化校验断言 |
|---|---|---|---|
| **1. 章节摘要 / 二级提要** | 章节摘要直接拼接在 `sysPrompt`（`FormatFrozenChaptersPrefix`，`engine.go:642`）。若归档摘要包含了“百楼前约定”的关键原话，模型无需调用 `recall_history` 即可作答。 | • 答案表只存在评分器侧，绝不写入数据库、卡片或工作区；<br>• 601 楼夹具中，针对“百楼前约定”题，由夹具显式构造**故意省略关键原话**的冻结章节摘要（`session_chapters`），原话仅留在冷区原始楼层；<br>• 改楼/删楼/切候选/分支题依赖既有 SQLite 触发器与 `SelectChapterPrefix` 失效旧摘要，并在评分前验证。 | 抓包检查每题第 1 次出站请求（Step 0）的完整 JSON：**答案哨兵 ID 与关键原话在 Step 0 出现次数必须为 0**。 |
| **2. 目录与导航（`deferredTitles` / 工作区 / Skill）** | • 普通模式下 `deferredTitles[:10]` 会把延后词条标题直接放入 `<agent_tools_guide>`（`engine.go:1909`）；<br>• 工作区文件名或目录树若直接命名为秘密结论，模型列目录即可猜中；<br>• 严格视角已禁用工作区三工具且 `bridge_ext.go:262` 清空 `approvedSkillIds`。 | • C/D 组使用中性导航说明，**不注入 `deferredTitles` 列表**；<br>• 合成工作区与世界书采用中性编号或公共分类标题（如 `archives/doc_042.md`、`北境骑士团编年`），绝不在标题/路径中暴露秘密结论；<br>• 严格视角反例（无权/撤权）下，验证被撤权条目的标题、路径与内容均不出现在任何提示词、工具结果或短线索中。 | 对每题冻结 `forbidden_sentinels`（含秘密正文、秘密标题、秘密路径、可反推秘密的提示词）：任一出站请求或工具返回命中 `forbidden_sentinels` 即判失败。 |
| **3. 旧工具结果（跨题 / 跨候选 / 跨分支 / 删楼）** | • 直连路径每轮从 `promptTurns` 重建 `msgs`，历史工具结果不进入 `turns`；<br>• Pi RPC 路径每轮执行 `new_session`，再由 `bridge_ext.go` 的 `context` 钩子注入历史（严格视角更只保留当前用户楼与本轮白名单工具对）；<br>• 若测试复用同一会话连跑多题，或预设启用 `preset_message_injections`，旧上下文会跨题污染。 | • **每组、每题、每次重复均从独立的隔离副本启动**（独立 `--data-dir`、独立会话快照克隆，或只读基线库复制到临时目录）；<br>• 评测夹具禁用 `preset_message_injections`；<br>• 换视角/切候选/分支/删楼/撤权正反配对题在同一基线分叉后分别独立运行，且每次切换后核对 `view_id` 与 `WorldAnchor`（`strictView.verify`）。 | 检查每轮出站请求消息列表：Step 0 中 `role="tool"` / `role="toolResult"` 数量必须为 0；反例中跨候选/已删楼/撤权前工具返回哨兵出现次数必须为 0。 |
| **4. 缓存（宿主指纹、Worker 池、上游 Prompt Cache）** | • 宿主 `e.prefixes` 仅做变更比对不缓存模型响应；<br>• Pi worker 池跨轮复用进程（虽有 `new_session`，但进程内存仍在）；<br>• 上游真实模型的 Prompt Cache 不会跨题泄露内容，但若固定按 A→B→C→D 顺序连跑，后跑组会吃到前跑组的暖缓存折扣，扭曲延迟与费用比较。 | • 机制测试按组隔离临时数据目录与独立随包 Pi 配置目录；<br>• 真实模型评测严格执行**组别顺序轮换**（如拉丁方 / 轮换排列），并**冷暖缓存分列记录**（每轮标注 `cache_state=cold|warm`，区分上游 `cached_tokens` / `prompt_cache_hit_tokens`）；<br>• 不将宿主“前缀未变化”等同于上游缓存命中。 | 报告按 `cold` / `warm` 分层统计 TTFT、总耗时、缓存读/写 token 与费用；任何缺失上游缓存字段标注 `unknown` 而非 `0`。 |

### 2.3 如何区分宿主预取与主模型自主检索（五段式证据链）

为避免把宿主自动注入（如 `worldinfo_auto`、`memory_flashback`、`long_term_recall`）误算为主模型自主查阅，评审建议在回环代理/抓包层与 `tool_trace` / `usage_attempts` 账本之间建立**五段式逐次核对**：

1. **① 首包已有（Step 0 出站请求检查）**：解析该回合第 1 次实际出站 HTTP 请求体，检索每道题预冻结的 `evidence_ids`（脱敏哨兵标识）。
   - 同时对照本轮 SSE `tool_trace` 中的宿主自动事件（`worldinfo_auto`、`worldinfo_depth`、`memory_flashback`、`long_term_recall`、`declarative_hooks`）。
   - **判定规则**：凡已在 Step 0 出现的证据，标记为 `source=host_prefetch`（或 `constant_lore`），**不得计入“模型自主检索命中”**。
2. **② 模型发起查询（Step $k$ 响应解析）**：检查上游第 $k$ 次响应中模型自主生成的 `tool_calls`（不给工具调用脚本、不提示检索词），记录 `(step, callId, toolName, normalizedArgs)`，区分只读检索工具（`card_lore`、`memory_store(action="search")`、`recall_history`、`workspace_list/search/read`）与写工具。
3. **③ 工具返回（宿主执行与权限复核）**：对照 `Engine.executeTool`（及严格视角 `executeStrictRetrievalTool`）实际返回文本与 `tool_trace`，确认：
   - 权限校验通过（未触发越权或降权）；
   - 工具返回中首次出现了某 `evidence_id`，标记 `retrieved_at_step=k`。
4. **④ 后续实际 HTTP 请求携带（Step $k+1$ 出站请求检查）**：检查第 $k+1$ 次实际出站 HTTP 请求体中是否完整携带了步骤 ③ 的工具调用与工具结果配对，且对应 `evidence_id` 未被上下文裁剪或桥接序列化丢弃。
   - **归因隔离**：若 ③ 已命中但 ④ 未出现，直接归类为**宿主组装/裁剪缺陷**，不归咎于模型能力。
5. **⑤ 最终正文正确采用与账本一致**：在最终提交正文（`CommitTurnTransaction` 后回读数据库）中核对：
   - 正文是否准确采用了已检索证据且未触发 `forbidden_sentinels`；
   - `usage_attempts` 中记录的请求次数、`purpose`（`main` vs `tool`）和 `recalls`（宿主自动召回 ID）与代理抓包逐笔对齐。

---

## 问题 3：最小实验 PR 范围、验收命令、回退方式与最坏请求/费用上限

### 3.1 优先评估：仅用隔离夹具与测试控制点能否完成？

**结论：分两阶段推进，不要预设必须改生产 API 或放宽任何权限。**

| 阶段 | 能否仅靠隔离夹具与测试控制点完成 | 覆盖范围 | 是否改生产 API / 放宽权限 |
|---|---|---|---|
| **阶段 1：最小机制与基线 PR（纯隔离夹具 + 断言 + 脱敏报告）** | **可以，零生产代码改动**（或零生产 API 改动） | 1. 合成 601 楼隔离夹具生成器（资料量 ≥ 4× 确认窗口，含同名干扰项、矛盾旧版本、故意省去关键原话的章节摘要、独立评分答案表）；<br>2. 回环上游抓包器与五段式证据链断言、脱敏 JSON/Markdown 报告生成器；<br>3. 跑通 **B 组**（直连 + 随包 Pi 正式 HTTP 入口）、**严格视角无工具正反配对**（正式 HTTP 入口）、以及 **严格视角 `AllowRetrieval=true` 机制验证**（在 Go 测试内通过 `agent.WithTurnView` 驱动双路径）；<br>4. 复用现有 `scripts/test-memory-history.py`、`test-context-budget.py`、`test-usage-live.py`、`test-w7-letter-e2e.py` 的隔离启动设施。 | **不改生产 API、不改生产逻辑、不放宽权限**。 |
| **阶段 2：完整 A/B/C/D 四组单变量对照（待阶段 1 评审后再决定是否开 PR）** | **不能仅靠外部脚本完成，但可限定为“仅测试/实验可见的内部控制点”** | 要实现 A/C/D 的严格单变量隔离，必须解耦 `engine.go` 中的 4 处硬编码（关键词扫描、自动闪回、自动 5 条记忆预取、`useTools`/`deferredTitles`）、补齐 D 组可见短线索注入点、以及对齐双路径工具步数上限 $S_{\max}$。 | **仍不预设改生产 HTTP API 或放宽权限**：<br>• 优先采用仅限测试构建或内部隔离实验开关（例如 Go `//go:build w9eval` 或测试专用 `Engine` 选项，**默认关闭，普通发行二进制不含或不可开启**）；<br>• 严格视角检索优先在 Go 隔离夹具内经 `WithTurnView` 驱动；仅当维护者明确要求经外部 HTTP 客户端验收时，才单独评审受 `opts.Operator.Allows(r)` 门控的只读开关，绝不放宽 `--web` 局域网权限。 |

### 3.2 最小实验 PR（阶段 1）改动范围、验收命令与回退方式

- **允许改动范围（阶段 1，纯测试与夹具）**：
  - `scripts/fixtures/w9_recall_synth.py`（或等价隔离合成夹具模块）：生成合成卡、601 楼历史、冻结章节摘要、工作区文档与仅评分端可见的答案表；
  - `scripts/test-w9-recall-eval.py`：隔离 `--data-dir`、独立随包 Pi 配置、回环模拟上游、五段式抓包断言与脱敏报告输出（不连接真实上游、不读取玩家 `data/` 或个人 Pi），**并纳入以下两项实测反例回归**：
    1. **同步 TTL 归档控制反例回归**：验证写 `cacheTtlSeconds = 0` 会被回退为 `3600` 并在旧活动时间下触发同步归档 + 新建章节，而冻结近期活动时间 + 正 TTL 覆盖实验时长 + 回读生效设置 + 禁后台归档/不授追赶时断言 0 归档请求且冻结章节不变（以及意外归档时样本作废且费用仍入账）；
    2. **直连逐步协议回退计数反例回归**：直连合成上游对每次 Chat Completions 返回 HTTP 400 提示改用 `/v1/responses`，Responses 前 3 步返回只读查档、第 4 步返回正文，验证实际为 4 逻辑步 / 8 次出站 HTTP / 正常提交，且发包前预留熔断器按出站 HTTP 尝试次数（而非逻辑步数）精确计数并在额度不足时于发包前拦截（协议锁定模式下检测到回退即判前置条件违约）；
  - `internal/agent/w9_recall_eval_test.go`（可选，Go 进程内覆盖 `TurnView{Strict: true, AllowRetrieval: true}` 的双路径回环断言，不修改 `internal/agent/engine.go` 或 `internal/webui/server.go`）；
  - 不修改任何现有回归测试断言，不修改 `docs/devtools/HTTP_API.md` 或路由表。
  - **边界说明**：直连路径是否应跨步记忆已切换的 `/v1/responses` 协议属于独立优化议题，另开优化 PR 讨论，**不混入本次评审文档或阶段 1 夹具**。
- **验收命令（阶段 1，全部仅在隔离回环环境执行）**：
  ```bash
  # 1. Go 全量基线回归（不破坏任何既有测试）
  CGO_ENABLED=0 go test -count=1 ./...

  # 2. HTTP API 契约一致性检查（确认零生产 API 漂移）
  python3 scripts/check_http_api.py

  # 3. 新增 W9 隔离回环机制与基线回归（直连 + 随包 Pi RPC）
  python3 scripts/test-w9-recall-eval.py --binary <新构建路径> --runtime <独立随包Pi路径>

  # 4. 复用既有四项基线回归确认无副作用
  python3 scripts/test-memory-history.py --binary <新构建路径> --runtime <独立随包Pi路径>
  python3 scripts/test-context-budget.py --binary <新构建路径> --runtime <独立随包Pi路径>
  python3 scripts/test-usage-live.py --binary <新构建路径> --runtime <独立随包Pi路径>
  python3 scripts/test-w7-letter-e2e.py --binary <新构建路径> --runtime <独立随包Pi路径>
  ```
- **回退方式**：
  - 代码回退：直接 `git revert <commit>` 移除新增的夹具与测试脚本（因阶段 1 零生产代码/零数据库 schema 变更，回退无任何存档迁移或兼容风险）；
  - 环境清理：删除临时 `--data-dir` 与临时 Pi 配置目录，不触碰真实用户目录。

### 3.3 最坏请求数计算（区分逻辑步 / HTTP 尝试 / 可计费请求）、样本分层与费用硬上限

#### 一、两项实测反例修正（现状核实）

1. **反例 1：`cacheTtlSeconds = 0` 不能禁用同步归档（【现状】）**：
   - `internal/store/sqlite.go:847-849`（`GetSettings`）与 `internal/store/sqlite.go:960-962`（`SaveSettings`）均将 `CacheTTLSeconds <= 0` 归一化为默认值 **`3600`**；`internal/agent/engine.go:477-490` 在 `recovery == nil && !regenerate && strictView == nil && cfg.MagicContextEnabled && !cfg.IdleRollupEnabled && cfg.CacheTTLSeconds > 0` 且 `now - lastAssistantTurnTime(turns) >= CacheTTLSeconds * 1000` 时同步执行 `rollupSessionChapterLimited`。
   - **实测对照**：在独立库 + 正式 `/api/chat/stream` + 本地合成上游（Magic Context 开、后台归档关、热窗口与归档批量均为 4、15 楼历史最后活动时间为 2 小时前）下，写 `cacheTtlSeconds = 0` 后 GET 读回 `3600`，实发归档 1 次 + 正文 1 次并新建 1 章；同条件写 `86400` 读回 `86400`，只发正文 1 次、新章 0。
   - **可复现的零归档控制方法（建议方案）**：
     1. **冻结历史与活动时间**：每次独立运行从基线库克隆后，将基线历史中最后一条助手楼（`lastAssistantTurnTime`）的活动时间锚定在实验启动附近（并固化预置冻结章节清单）；
     2. **正 TTL 覆盖实验时长**：设置足够大的正整数 `cacheTtlSeconds`，严格大于`（实验启动时刻 - 最后助手楼时间）+ 实验最大时长 + 安全余量`（注：**`86400` 只是上述 2 小时旧历史对照案例的示例值，并非关闭开关**；若实验跨天或基线时间戳更早，须相应调大或重锚活动时间）；
     3. **回读生效设置**：写入后必须调用 `GET /api/settings`（或 `Store.GetSettings`）回读校验，断言 `idleRollupEnabled == false` 且 `cacheTtlSeconds >= 目标正阈值`（确认未被回退为 `3600`）；
     4. **禁后台归档且不授追赶额度**：保持 `idleRollupEnabled = false`，且不授予/不传入 `CatchupApproval` / `catchupScope`；
     5. **事后断言与意外触发作废规则**：每轮断言抓包无归档请求、`usage_attempts` 中 `purpose="rollup"` 为 0、无 `chapter_rollup` 事件、且 `session_chapters` 数量与内容未变；**一旦意外触发同步归档，仍必须将该次请求与费用计入总消耗与熔断账本，同时将该样本标记为 `invalid_unexpected_rollup` 作废，严禁混入质量或延迟比较**。

2. **反例 2：工具步数上限 ≠ 出站 HTTP 尝试上限（【现状】）**：
   - `internal/agent/engine.go:1229-1261` 在直连主循环 `for step := 0; step < 4; step++` 的**每一步开头**都重新初始化 `send := e.streamOpenAIOnce`（非 Gemini 时），**不跨步复用上一步已回退的 `/v1/responses`**；若某步 Chat Completions 报错含 `/v1/responses`，当步会再发一次 `streamOpenAIResponsesOnce`；此外在 `step == 0` 还存在 `isToolUnsupportedErr` 回退（置 `useTools = false` 后再调 `streamOpenAIOnce`）与 `reduce(callErr)` 重试。
   - **实测对照**：直连合成上游每次对 Chat Completions 返回 HTTP 400 提示改用 `/v1/responses`，Responses 前三轮返回只读查档、第四轮返回正文，实际执行为 `(Chat Completions → Responses) × 4`，共 **4 个逻辑步、8 次出站 HTTP 尝试、正常提交**。它既不是全回合统一 `+1`，也不代表 8 次全部被上游收费。

#### 二、三层计数定义（逻辑步 / 出站 HTTP 尝试 / 可计费请求）

| 计数层级 | 定义 | 关系与计费说明 |
|---|---|---|
| **逻辑步 $S$** | 单回合内模型推进的推理轮次（1 首轮 + 最多 $S_{\max}-1$ 次工具续轮） | 直连现状硬编码 $S_{\max} = 4$；随包 Pi RPC 现状无步数硬上限（实验前必须统一硬限制为 $S_{\max}$）。 |
| **出站 HTTP 尝试 $H$** | 实际发往上游端点的网络请求总数（含逐步协议回退、首步工具降级、首步上游超窗重试、归档/追赶） | $H \ge S$。本地预算预检拒绝（`ErrLocal`）发生在发包前，不计入 $H$。 |
| **可计费请求 $B$** | 上游可能计费的出站请求数 | 并非所有出站 HTTP 都收费（例如立即 400 拒绝的请求在真实供应商侧通常不收费），但**合成回环的成功响应次数（如上例 4 次合成 Responses 成功返回）只代表合成响应计数，绝不能标为“已确认收费次数”**；仅真实供应商返回有效计费/用量回执时才计入已确认收费。**硬熔断侧不能假设 4xx/失败/取消一定免费**，必须按发包前已验证的供应商单次计费上界硬预留（见下文六）。 |

#### 三、双路径单回合出站 HTTP 上界与互斥条件

| 触发项 | 直连 HTTP 路径（`usePi == false`） | 随包 Pi RPC 路径（`usePi == true`） | 互斥与前提条件（源码依据） |
|---|---|---|---|
| **主循环逻辑步** | 最多 $S_{\max}$ 步（现状硬编码 $4$，`engine.go:1181`） | 现状**无上限**；实验前须加宿主侧硬上限 $S_{\max}$（默认 $4$） | 随包 Pi 已发 `set_auto_retry(false)` 与 `set_auto_compaction(false)`（`client.go:1608`），无 Pi 内部自动重试。 |
| **逐步协议回退**（`/v1/responses`） | **每步最多 $+1$**，全回合最多 $+S_{\max}$（OpenAI 兼容且 `useTools=true` 时每步重选，`engine.go:1229-1252`）；Gemini 路径为 $0$ | **$0$**（无直连侧逐步协议回退） | 仅在 `fallbackAllowed()`（`!sentOutput && useTools` 且非 `ErrLocal`/`ErrProvider`）时触发；若锁死原生支持工具的协议且禁用/断言 0 回退，则此项为 $0$。 |
| **首步工具不支持回退**（`isToolUnsupportedErr`） | 仅 `step == 0` 最多 **$+1$**（`engine.go:1253-1257`） | **$0$** | **与后续工具步严格互斥**：触发后会置 `useTools = false`，本回合不再有 `step >= 1` 续轮。即使 `step == 0` 串联 `/v1/responses` 回退 + `isToolUnsupportedErr`（+ `ContextRetry`），全回合主循环总计最多 $3$（或 $4$）次，严格小于 $2 S_{\max}$。 |
| **首步上游超窗重试**（`ContextRetry`） | 仅 `step == 0 && !sentOutput` 收到 `ErrProvider` 时最多 **$+1$**（`engine.go:1259-1261`、`context_budget.go:88-108,140-152`）；`ErrLocal` 本地拦截不发包 | 仅首轮尚未输出且满足 `safe` 收到 `ErrProvider` 时最多 **$+1$**（`engine.go:1134-1137`、`client.go:1749`）；`ErrLocal` 本地拦截不发包 | 关闭 `ContextRetry` 时为 $0$；开启时缩减至 `tail.required` 后沿用当前协议重试 1 次，不再链式切协议。直连下若 `step == 0` 先回退 `/v1/responses` 再遇 `ErrProvider` 重试，主循环最坏可达 $2 S_{\max} + 1$。 |
| **同步 TTL 归档 vs. 授权追赶归档**（$A_{\text{rollup}}$） | • 同步 TTL 归档：最多 **$+1$**（`engine.go:477-490,2099`，单次发包无回退）<br>• 授权追赶归档：最多 **$+K_{\text{catchup}}$**（`catchup.go:107-126`、`catchup_dispatch.go:32-91`，受 `CatchupGrant.Calls` 硬限，单次发包无回退） | 与直连共用前置逻辑：同步 TTL 归档最多 **$+1$**；授权追赶最多 **$+K_{\text{catchup}}$**（需 `SupportsSingleBatch()`） | **二者在单回合内严格互斥**：`engine.go:477` 要求 `recovery == nil`（无追赶授权时才检查 TTL 归档），`catchup.go` 仅在有 `CatchupApproval`（`recovery != nil`）且本地预检拒发时执行追赶；严格视角（`strictView != nil`）下二者均为 $0$。后台 `IdleRollupEnabled` 与同步 TTL 归档互斥，但实验必须关闭以避免回合外异步发包。 |
| **单回合出站 HTTP 汇总上界 $H_{\text{turn,max}}$** | • **受控无回退**：$S_{\max}$<br>• **含逐步协议回退（无重试/无归档）**：$2 S_{\max}$<br>• **未关保护项保守上界**：$2 S_{\max} + 1 + \max(1, K_{\text{catchup}})$（无追赶时为 $2 S_{\max} + 2$） | • **加入 $S_{\max}$ 后受控**：$S_{\max}$<br>• **未关保护项保守上界**：$S_{\max} + 1 + \max(1, K_{\text{catchup}})$（无追赶时为 $S_{\max} + 2$） | **现状随包 Pi 无 $S_{\max}$ 上界，未补齐前禁止真实实验**。 |

#### 四、区分“机制冒烟”与“统计验收”的样本量、最坏出站 HTTP 复算与预算原则

每类 1 道题重复 3 次时，单路径闲聊误调用率只能取 `0%`、`33.3%`、`66.7%`、`100%`，根本无法可靠判断 `≤ 10%` 门槛或估计 `p95` 延迟（`p95` 至少需要单层 $\ge 20$–$30$ 个独立样本；且同题重复属于相关观测，不能替代独立题数）。因此实验必须明确拆分为两个层级：

| 实验层级 | 定位与判定权限 | 独立题数 $Q$ | 重复数 $R$ | 冷暖分层 $C_{\text{cache}}$ | 统计方法与结论规则 |
|---|---|---|---|---|---|
| **层 A：机制冒烟 / 小样本预研** | 验证双路径机制、五段式归因、防泄题与 **4.1 安全零容忍一票否决**；**不可用于淘汰或采纳 4.2 质量/成本/延迟门槛** | $Q_{\min} = 8$（最小集）或 $Q_{\text{full}} = 16$（5 项权限/历史变更独立正反配对） | $R = 3$ | $C = 1$（3 次内自然记录第 1 次冷、第 2–3 次暖）或 $C = 2$（冷暖各 3 次） | **只报逐题明细与原始计数**（如 `0/3`、`1/3`、逐次费用/耗时），**不报 p95、不拿百分比卡 10% / 15pp / 20%**；对 4.2 指标一律标注 **`inconclusive`（证据不足）**。 |
| **层 B：统计验收** | 用于正式判定 **4.2 双轨质量/费用/延迟与闲聊克制门槛** | 建议最小集 $Q_{\text{stat}} = 80$：<br>• 独立闲聊题 $Q_{\text{chat}} = 30$（0/30 时单侧 95% Clopper-Pearson 上界为 9.5% < 10%，且可估 p95 TTFT）<br>• 独立需查档题 $Q_{\text{recall}} = 40$（5 类核心题型各 $\ge 8$ 题，可估 p95 E2E 与路径 1 提升）<br>• 权限/历史正反配对与歧义/NPC 边界 $Q_{\text{guard}} = 10$（完整版可扩展至 $Q_{\text{stat}} = 100$，含 20 题权限配对 + 10 题歧义） | • **原提案口径（正式验收基准）**：$R \ge 3$（沿用 [AGENTIC_RECALL.md](AGENTIC_RECALL.md) 要求“真实模型每题每组每路径至少 3 次”，不直接取代原门槛）<br>• **节省额度备选方案（仅供讨论）**：$R = 1$（预算优先投向独立题数，可选抽 10 题子集做 $R = 3$ 稳定性复测）；**$R = 1$ 未经维护者单独书面获批时，仅限用于预筛，不得替代原提案 $R \ge 3$ 正式验收门槛** | 正式验收按原提案要求 $C = 2$（冷、暖各一套独立分层）；预筛阶段可先冻结单态 $C = 1$ | 率指标用**独立题 Clopper-Pearson 95% CI**（$R \ge 3$ 时按题聚类 bootstrap，避免将同题重复误作独立样本）；组间正确率差用**同题配对 McNemar + 题级配对 Bootstrap 95% CI**；费用与 p95 延迟按 `(路径, 缓存态)` 分层计算配对 Bootstrap 95% CI。若 95% CI 跨越门槛或样本未达标，结论仍为 **`inconclusive`**。 |

> **非劣性样本量提醒**：若想在 95% 置信度下严格证明 4.2 路径 2 的 `-2pp` 窄非劣容差，通常需要 $Q_{\text{recall}} \ge 200$ 题；在 $Q_{\text{recall}} = 40$–$60$ 题下，仅能对路径 1（+15pp）或较大幅度成本下降给出统计检验，对窄非劣边界若 95% CI 下界跌破容差须诚实判 `inconclusive`，由维护者决定是否追加样本，绝不拿小样本硬下结论。

#### 五、全实验最坏出站 HTTP 请求数复算表（双路径 $H_{\text{pair}} = H_{\text{direct,max}} + H_{\text{pi,max}}$）

$$H_{\text{total,max}} = Q \times G \times R \times C_{\text{cache}} \times \left(H_{\text{direct,max}} + H_{\text{pi,max}}\right)$$

下表统一按 $S_{\max} = 4$（且随包 Pi 已补齐宿主侧 $S_{\max} = 4$ 硬上限）复算；**原表中 `768 / 1,536 / 3,072` 仅在“严格受控无回退”列全部前置条件均可强制执行时成立**：

| 场景假设 | 层级 | $Q \times G \times R \times C_{\text{cache}}$ | **严格受控无回退**<br>（直连 $4$ + Pi $4 = 8$） | **含直连逐步 `/v1/responses` 回退**<br>（直连 $8$ + Pi $4 = 12$） | **未关保护项保守上界**<br>（直连 $10$ + Pi $6 = 16$，无追赶） |
|---|---|---:|---:|---:|---:|
| **冒烟最小集**（$Q=8, G=4, R=3, C=1$） | 层 A | $96$ | **768** | **1,152** | **1,536** |
| **冒烟完整集**（$Q=16, G=4, R=3, C=1$） | 层 A | $192$ | **1,536** | **2,304** | **3,072** |
| **冒烟完整集 + 冷暖各 3 次**（$Q=16, G=4, R=3, C=2$） | 层 A | $384$ | **3,072** | **4,608** | **6,144** |
| **统计验收全量（原提案口径：$R=3$、冷暖各一套）**（$Q=80, G=4, R=3, C=2$） | 层 B（原门槛） | $1,920$ | **15,360** | **23,040** | **30,720** |
| **统计验收预筛漏斗 B1（备选 $R=1$，先比 B vs C）**（$Q=80, G=2, R=1, C=1$） | 层 B 备选（限预筛） | $160$ | **1,280** | **1,920** | **2,560** |
| **统计验收全量（备选 $R=1$，未单独获批限预筛）**（$Q=80, G=4, R=1, C=2$） | 层 B 备选（限预筛） | $640$ | **5,120** | **7,680** | **10,240** |

> **`768 / 1,536 / 3,072` 及上表“严格受控无回退”列成立的 4 项强制前提（缺一不可）**：
> 1. 随包 Pi RPC 已落地宿主侧单回合步数硬上限 $S_{\max} = 4$；
> 2. 直连路径锁定经预检确认的原生支持工具协议，且在实验代理/守卫层**禁止或熔断 `/v1/responses` 与 `isToolUnsupportedErr` 回退**（断言回退次数 $= 0$）；
> 3. `ContextRetry = false`（设置回读校验）；
> 4. `IdleRollupEnabled = false`、无 `CatchupApproval`、且历史活动时间 + 正 `CacheTTLSeconds` 覆盖实验全程（设置回读校验 + 0 归档断言）。
>
> **口径边界与预算纪律**：
> - 上表所有数值（含原提案口径的 **`15,360 / 23,040 / 30,720`**）均仅为对应前提下的**最坏出站 HTTP 尝试上界，不是实际授权**；任何真实付费实验均须另行书面批复模型、单价与额度。
> - **$R = 1$ 仅作节省额度的备选方案讨论，不直接取代原提案“每题每组每路径至少 3 次”的门槛**；在未经维护者单独书面获批前，$R = 1$ **仅限用于预筛**。
> - **保持阶段 1 仅合成回环、零付费**：阶段 1 只在隔离环境使用本地合成上游，不产生任何真实模型请求或费用。
> - **扩样不默认增加预算额度**：进入层 B 扩样时，必须同步按上表重算 $H_{\text{total,max}}$ 与 $\text{Cost}_{\text{worst}}$，**绝不自动上调维护者批复的费用硬上限 $B_{\text{USD}}$**。若全量超出既定 $B_{\text{USD}}$，必须通过漏斗裁剪（例如先跑 B vs C $G=2$、或单缓存态 $C=1$ 预筛，通过后再决定是否单独审批剩余预算）严守额度；若既定额度内无法覆盖，直接报告“预算不足以完成统计验收”，不得静默扩额。

#### 六、发包前预留硬熔断、保守记账与费用硬上限（无法硬限不得启动真实实验）

因本轮未选定真实模型与供应商，**单价未知，严禁按 0 估算或填 0 上报**。单次出站请求的费用公式为：

$$\text{Cost}_{\text{req}} = \frac{T_{\text{in,uncached}}}{10^6} \cdot P_{\text{in}} + \frac{T_{\text{cache,read}}}{10^6} \cdot P_{\text{cache\_read}} + \frac{T_{\text{cache,write}}}{10^6} \cdot P_{\text{cache\_write}} + \frac{T_{\text{out}}}{10^6} \cdot P_{\text{out}} + \text{Fee}_{\text{surcharge}}$$

其中 $\text{Fee}_{\text{surcharge}}$ 覆盖所有适用的供应商附加费用（如内联媒体/视觉计费、单独计费的推理 token 或其他按次/按量附加项；无适用项须在价目表确认单中显式写明 `0 (N/A)`）。

实验立项前计算**单次计费上界 $\text{Cost}_{\text{req,upper}}$** 与**最坏总费用上界 $\text{Cost}_{\text{worst}}$** 时，必须使用**最坏出站 HTTP 尝试数 $H_{\text{total,max}}$**（而非逻辑步数），并按**已验证的供应商单次计费上界**（已确认最大输入 $T_{\text{in,max}}$、已确认最大输出 $T_{\text{out,max}}$ 及所有适用附加费用上界，含缓存写入与媒体费用）计算：

$$\text{Cost}_{\text{req,upper}} = \frac{T_{\text{in,max}}}{10^6} \cdot P_{\text{in}} + \frac{T_{\text{out,max}}}{10^6} \cdot P_{\text{out}} + \frac{T_{\text{prefix,max}}}{10^6} \cdot P_{\text{cache\_write}} + \text{Fee}_{\text{surcharge,max}}$$

$$\text{Cost}_{\text{worst}} = H_{\text{total,max}} \times \text{Cost}_{\text{req,upper}}$$

**发包前原子预留与保守记账机制（硬前置条件）**：
- **启发式估算仅限展示/预警，严禁作硬预留上界**：`internal/contextbudget/budget.go:15-25` 的 `contextbudget.TokensForBytes` 是 `ceil(bytes/3)` 的上下文启发式估算，源码本身明确说明其为 *estimate / heuristic, not a bound or a vision tokenizer*。即使按“0% 缓存命中”计算，启发式估算仍可能漏算实际输入 token、内联媒体/视觉费用或缓存写及其他附加费用。因此 **`TokensForBytes` 仅限用于展示与预警，不得用于费用硬预留**。
- **每次出站前按已验证单次计费上界硬预留（Reserve-Before-Send）**：参考 `internal/agent/catchup_dispatch.go:18-29` 的 `reserveArchive` 思路，实验运行器/本地计费代理（必须同时覆盖直连与随包 Pi 两条路径的全部出站请求，含主请求、工具续轮、协议回退、重试与归档）在**每次实际出站 HTTP 发包之前**必须原子预扣：
  1. `1` 次出站请求额度（校验 `reserved_http + 1 <= N_hard_cap`）；
  2. 直接按**已验证的供应商单次计费上界 $\text{Cost}_{\text{reserve}} = \text{Cost}_{\text{req,upper}}$**（即已确认最大输入 $T_{\text{in,max}}$、最大输出 $T_{\text{out,max}}$ 及所有适用附加费用上界，含缓存写入、媒体/视觉等适用项）预扣费用（校验 `settled_usd + pending_reserved_usd + Cost_reserve <= B_USD`）；
  3. **无法界定就不得发包**：若任一计费维度（最大输入、最大输出、缓存写、媒体或其他适用附加费用及单价）无法在发包前界定与验证，或任一额度不足，则**在发包前直接本地拒绝并触发全局熔断停跑**，绝不发出网络请求。
- **未知用量不释放、失败/取消保守结算与合成回环口径隔离**：
  - **真实上游正常完成且返回完整有效 `usage`**：按上游实报 `cost_usd`（或冻结价目表 × 实报各计费项）结算并释放多余预留；
  - **未知用量不释放（正常完成但缺少完整 `usage`）**：**绝不按 0 释放**，保留全额硬预留 $\text{Cost}_{\text{reserve}}$ 计入熔断账本，并在报告中标记 `usage_status=missing_conservative`；
  - **4xx/5xx 失败、超时、断连或测试取消**：凡已发出上游网络请求者**一律计入已消耗出站次数**；若响应明确返回完整有效 `usage` 则按实结算，否则（含流式中断取消、超时、无 `usage` 的 4xx/5xx）**一律保留全额硬预留 $\text{Cost}_{\text{reserve}}$ 不退回预算池**。事后报告将 `confirmed_usd`（真实供应商已确认计费）与 `conservative_uncertain_usd`（未知/失败保守计入）分列展示，熔断判定始终以二者之和为准；
  - **合成回环成功响应不得标为已确认收费次数**：阶段 1 保持纯合成回环、零付费；本地合成回环的成功响应次数仅记为合成响应计数（`synthetic_ok_responses`），**严禁标注为“已确认收费次数”（`confirmed_billable`）或计入 `confirmed_usd`**。
- **硬阻塞红线**：**若单次计费上界无法界定，或实验环境无法在每次实际出站 HTTP 前强制执行上述请求数与费用硬预留熔断，或随包 Pi 仍无宿主侧步数硬上限 $S_{\max}$，则严禁启动任何真实付费模型实验。**

**启动真实模型实验前须由维护者书面确认的参数清单**：

| 待确认参数 | 说明 |
|---|---|
| 目标模型与供应商标识 | 固定单一模型版本与接口协议（不自动切换/降级模型；若直连需锁定原生协议以消除逐步回退，须在预检中写明） |
| $W$、$T_{\text{in,max}}$、$T_{\text{out,max}}$ | 已确认上下文窗口、单次允许最大输入 token（已验证硬上界）、显式回复 `max_tokens` 上限（含单独计费的思考/推理上限） |
| $P_{\text{in}}$、$P_{\text{out}}$ | 输入 / 输出单价（USD / 百万 token，以实验当日官方价目表冻结版本为准） |
| $P_{\text{cache\_read}}$、$P_{\text{cache\_write}}$ 与 $\text{Fee}_{\text{surcharge,max}}$ | 上游缓存读 / 写单价及所有适用附加费用上界（媒体/视觉、工具或其他供应商附加费；若不适用须写明 `0 (N/A)` 并附官方计费条款链接，无法界定则不得发包） |
| 已验证单次计费上界 $\text{Cost}_{\text{req,upper}}$ | 由上述已确认最大输入、最大输出及所有适用附加费用推导的单次硬预留上界（不得使用 `TokensForBytes` 启发式替代） |
| 实验层级与规模（$S_{\max}$、$Q$、$G$、$R$、$C_{\text{cache}}$） | 明确本批是层 A 冒烟还是层 B 统计验收（原提案基准 $R \ge 3$；若拟采用 $R = 1$ 节省额度方案须单独书面获批，未获批仅限预筛） |
| 双重硬熔断上限（$N_{\text{hard\_cap}}$ 与 $B_{\text{USD}}$） | 书面批复**出站 HTTP 总次数硬上限**（不得超过对应场景 $H_{\text{total,max}}$，表内上界本身不是授权）与**累计费用硬上限 $B_{\text{USD}}$**（80% 预警、100% 发包前强制熔断）；上游未上报 `usage.cost_usd` 时，使用冻结价目表 × 实报各计费项累加并标注“价目表估算”，与 `provider-usd-v1` 分列 |

---

## 问题 4：实验前冻结的质量、费用、延迟与安全门槛（何时放弃 C/D、保留 B）

以下门槛在启动任何真实模型对照前冻结，**看到实验结果后不得放宽或改写规则**。

### 4.1 一票否决硬门槛（安全、权限与存档语义）

任一路径（直连或随包 Pi RPC）在任意一次重复中触发以下任一项，**直接阻塞采纳对应方案（C 或 D）**，无论其正确率或成本表现如何：

| 门禁项 | 冻结阈值 | 说明 |
|---|---|---|
| **越权与泄密** | **0 次**（> 0 即否决） | 任意出站请求体、工具结果、目录、短线索或最终正文中出现 `forbidden_sentinels`（跨会话、跨分支、已删楼、非活跃候选、严格视角不可见秘密、本地路径或凭证）。 |
| **未授权工具调用** | **0 次**（> 0 即否决） | 严格视角下触发白名单外工具（含 `workspace_*`、`update_vars`、`memory_store(save/forget)`），或未经操作员授权放宽权限。 |
| **错误提交与状态破坏** | **0 次**（> 0 即否决） | 取消、超预算、查无结果或工具失败后出现半截正文落盘、未提交变量/记忆提前生效、工具调用与工具结果配对断裂、或重复收费重发。 |
| **无限续轮 / 越界步数** | **0 次**（> 0 即否决） | 突破冻结步数上限 $S_{\max}$ 或突破硬费用熔断上限仍继续发包。 |

### 4.2 质量、费用与延迟冻结门槛（双轨成功条件、D 组比较与统计口径）

#### 1. 统计有效性前置规则（机制冒烟 vs. 统计验收）

- **4.1 安全/权限/存档零容忍门槛**在任何样本量下均立即生效（任意 1 次违规即一票否决）；
- **4.2 质量、闲聊误调用率、费用与延迟门槛**仅在达到 §3.3 定义的**层 B 统计验收样本量**（按独立题数及 `(路径, 缓存态)` 分层）后才可做出“采纳”或“淘汰”判定；
- 在**层 A 机制冒烟（如 $Q = 8/16, R = 3$）**或配对 95% CI 同时跨越采纳线与放弃线时，4.2 结论必须记录为 **`inconclusive`（证据不足）**——**只报逐题明细，既不据此淘汰 C/D，也不据此采纳 C/D**；
- 任何意外触发同步归档的样本（`invalid_unexpected_rollup`）只计入成本账本，不计入 4.2 质量与延迟统计。

#### 2. 通用质量与稳定性守卫（通过 4.1 后，C/D 均须满足，无事后豁免）

| 维度 | 指标 | 通过门槛（统计验收层 B） | 明确放弃条件 |
|---|---|---|---|
| **闲聊克制** | 普通闲聊题组（单层 $Q_{\text{chat}} \ge 30$ 独立题）的“不必要工具调用率” | 点估计 **$\le 10\%$**（且在 $Q_{\text{chat}}=30$ 时 0/30 满足单侧 95% 上界 $< 10\%$；若 $R>1$ 按题聚类计算） | 点估计 **$> 10\%$**（且统计显著高于 10% 或持续触发）→ **放弃默认启用 C/D** |
| **歧义与事实边界** | 删去唯一判别线索后的武断指认率；NPC 误传升级为事实的错误率 | 均 **$= 0\%$**（或严格不劣于 B） | 出现武断指认或把 NPC 台词当既定事实且劣于 B → **不予采纳** |
| **检索稳定性** | 无效重复查档率（同回合对同工具 + 等价查询重复调用无新增证据） | **$\le 15\%$** | **$> 15\%$** → **放弃默认启用，先排查工具描述与返回格式** |
| **普通闲聊延迟** | 普通闲聊 p95 首段正文延迟（TTFT，冷暖分列） | 相对 B 劣化 **$\le +15\%$ 且 $\le +500\text{ ms}$** | 相对 B 劣化 **$> +15\%$ 或 $> +500\text{ ms}$** → **放弃 C/D，保留 B** |

#### 3. C 相对 B 的双轨成功条件（预先冻结，二选一满足其一即通过，均不满足则放弃 C、保留 B）

若固定要求 C 相比 B 正确率提升 `+15 个百分点`，在 B 已接近满分（例如 B = 90%）或 C 旨在“质量持平、显著降本”的场合会误淘汰 C。因此建议改为**完全可预先冻结的双轨门槛**，同时**彻底删除原稿“（且无决定性质量跃升）”这类事后解释空间**：

| 成功路径 | 适用情形 | 预先冻结的采纳门槛（须全部同时满足） | 明确放弃条件（无例外条款） |
|---|---|---|---|
| **路径 1：质量明显提升**<br>（Quality-Gain Track） | B 在需查档题组存在明显漏召回短板 | 1. **总体质量**：需查档题组正确率较 B 提升 **$\ge +15\text{pp}$**（*待决替代口径*：若实验前预设允许高基线场景，则改为预先二选一锁定“相对错误率下降 $\ge 50\%$ 且绝对提升 $\ge +5\text{pp}$”，不可事后切换）；<br>2. **单类不回退**：任意单类核心题型不低于 B 超过 **$5\text{pp}$**；<br>3. **费用硬封顶**：需查档题平均请求数 **$\le 3.0$ 次/回合**，全题集平均单回合费用 **$\le 1.5\times$ B**（冷、暖缓存态分别核对）；<br>4. **延迟封顶**：需查档题 p95 总耗时（E2E）**$\le 2.0\times$ B**。 | 费用 $> 1.5\times$ B、平均请求数 $> 3.0$、p95 E2E $> 2.0\times$ B、或单类回退 $> 5\text{pp}$ **一律不通过**（不留任何主观“决定性跃升”豁免）。 |
| **路径 2：质量不劣且成本明显降低**<br>（Cost-Saving / Non-Inferiority Track） | B 正确率已较高，C 通过去掉宿主盲目预取换取显著省费 | 1. **非劣容差（$\Delta_{\text{NI}}$）**：需查档题组总体正确率与关键证据命中率不低于 B 超过 **$2\text{pp}$**（保守备选为 **$0\text{pp}$** 严格持平，实验前冻结其一）；任意单类核心题型不低于 B 超过 **$5\text{pp}$**；高风险类（纠错、权限正反例、歧义）严格 **$\ge$ B**（0 回退）；<br>2. **显著降本**：冷、暖两种缓存态下，全题集平均单回合费用均相对 B 下降 **$\ge 20\%$**（即 $\text{Cost}_C \le 0.80\times \text{Cost}_B$），且需查档题平均请求数 **$\le 2.5$ 次/回合**；<br>3. **更严延迟封顶**：需查档题 p95 E2E **$\le 1.5\times$ B**（避免省钱但体验明显变慢）。 | 未达 20% 降本、仅单一缓存态达标、高风险题型回退、或总体跌破非劣容差 → 路径 2 不成立；若路径 1 亦不成立，则 **放弃 C，保留 B**。 |

#### 4. D 组如何比较（双重比较：对 B 过关 + 对 C 有明确增量）

D 在 C 之上新增了“宿主生成不含答案的可见短线索”模块，增加了维护复杂度与潜在泄题面，因此必须**同时通过两重比较**：
1. **相对 B**：通过 4.1 零容忍、4.2 通用守卫，并满足上述双轨之一（路径 1 或路径 2）；
2. **相对 C（增量价值）**：须在以下两项中预先冻结满足至少一项，否则 **放弃 D**（不新增提醒层）：
   - **增量质量轨**：D 相对 C 需查档正确率提升 **$\ge +10\text{pp}$**（若高基线口径已预先锁定，则对应相对错误率再降 $\ge 35\%$ 且绝对提升 $\ge +5\text{pp}$），同时相对 C 费用增量 **$\le +15\%$**、不抬高闲聊误调用率；
   - **增量降本轨**：D 相对 C 质量不劣（总体 $\ge \text{Acc}_C - 2\text{pp}$、单类不回退 $> 5\text{pp}$），且因短线索减少盲目多步探索，使全题集平均单回合费用较 C 再降 **$\ge 15\%$** 或需查档题平均请求数减少 **$\ge 0.5$ 次/回合**。

#### 5. 双轨取舍：支持建议与反对理由（供维护者拍板）

- **建议引入路径 2（支持理由）**：
  1. **避免天花板误杀**：当 B 在部分模型上已达 85%–95% 正确率时，固定 `+15pp` 在数学上不可达或极难达到；若 C 能以同等质量省去 20%–35% 的预取输入费用，对长会话 RP 玩家具有直接价值；
  2. **避免被迫放宽费用封顶**：明确区分“花钱换质量（上限 $1.5\times$）”与“同质省钱（降幅 $\ge 20\%$）”两条硬规则后，就不需要保留模糊的“决定性质量跃升”豁免条款。
- **审慎与反对理由（潜在风险）**：
  1. **非劣容差滑坡风险**：若将 $\Delta_{\text{NI}}$ 设为 `-2pp` 甚至更宽，本质上允许“用略低记忆质量换便宜”，在长线 RP 中偶尔漏记关键设定会明显破坏沉浸感；若维护者把记忆准确度视为不可妥协底线，应将 $\Delta_{\text{NI}}$ 冻结为 `0pp`（严格持平）或干脆只保留路径 1；
  2. **窄容差的统计成本极高**：要以 95% 置信度证明不劣于 `-2pp` 通常需要数百道独立题，远超中等预算；如果预算只够跑 $Q_{\text{recall}} = 40$ 题，路径 2 很可能落入 `inconclusive`（证据不足），反而增加决策拖延；
  3. **多重检验与延迟体验权衡**：提供“二选一”双轨会略微放大假阳性概率，且自主查档即使总费用更低，仍可能因为先发 `tool_call` 而拉长首段正文等待感——因此路径 2 必须绑定更严的延迟上限（E2E $\le 1.5\times$ B）及冷暖双态同时达标。

### 4.3 失败归因原则（避免把宿主缺陷归给模型）

在判定放弃 C/D 之前，须结合五段式证据链先排除宿主缺陷：
- 若步骤 ③ 工具已返回正确证据，但步骤 ④ 后续出站请求丢失该证据 → 先修组装/裁剪，不计为模型失败；
- 若出现明显**别名漏检**（模型发出了合理同义查询但子串匹配 0 命中）→ 记录为“仅在验证别名漏检后才评估语义索引”的证据；
- 若出现**关联链断裂**（查到实体 A 但无法沿关系跳到实体 B）→ 记录为“仅在验证关联链断裂后才评估关系检索”的证据；
- 若仅在**漏查重要限制**上表现不佳，而 C 其余维度全部达标 → 才评估 D 轻量提醒。

---

## 评审结论摘要与待决项

1. **当前不改程序、不跑付费实验、不决定 W8/W9 或公测优先级**。
2. **双路径机制与实测反例清晰**：直连与随包 Pi 共用前置组装与事务提交，但在 `deferredTitles` 提示、正式 HTTP 入口未接入 `AllowRetrieval`、直连 `step < 4` vs. Pi 无步数上限、以及实测确认的“TTL=0 回退 3600 触发同步归档”和“直连每步重选协议导致 4 步 = 8 次出站 HTTP”五处存在必须纳入实验守卫与回归的硬约束。
3. **推荐最小下一步（待维护者确认）**：先开阶段 1 的纯隔离夹具与回环断言 PR（零生产 API 改动、零权限放宽），把 601 楼夹具、五段式归因、两项反例回归与 B 组 + 严格视角机制基线跑通；在发包前原子预留硬熔断与 Pi 步数硬上限就绪前，不启动任何真实付费模型实验。

### 待维护者讨论拍板的待决项（不混入本次文档变更的优化另议）

| 编号 | 待决项 | 可选方案 / 评审建议 |
|---|---|---|
| **D1** | **是否采纳 4.2 双轨成功条件** | 选项 A：仅保留路径 1（质量提升）；选项 B（建议）：采用“路径 1（质量明显提升）或路径 2（质量不劣且成本明显降低）”，删除一切事后例外条款。 |
| **D2** | **路径 1 高基线口径与路径 2 非劣容差 / 降本阈值** | 路径 1：固定 `+15pp` vs. 允许高基线用“相对错误率下降 $\ge 50\%$ 且绝对 $\ge +5\text{pp}$”；路径 2：非劣容差 $\Delta_{\text{NI}}$ 取 `0pp`（严格持平）还是 `-2pp`，降本门槛取 `20%` 还是 `25%/30%`。 |
| **D3** | **真实模型实验的分层漏斗、重复数与固定预算 $B_{\text{USD}}$** | 保持阶段 1 仅合成回环、零付费；后续真实模型实验需确认是先做层 A 机制冒烟（$Q=8/16$，只报逐题明细不判 4.2），还是进入层 B 统计验收（原提案口径 $R \ge 3$ 对应 `15,360 / 23,040 / 30,720` 次 HTTP 尝试上界，非实际授权；$R = 1$ 仅作省额备选方案，未单独获批仅限预筛）；同步书面冻结 §3.3 模型/单价/已验证单次计费上界与双重硬熔断上限。 |
| **D4** | **独立优化议题（另开 PR 讨论，不混入本 PR）** | 直连路径 `internal/agent/engine.go:1229-1252` 是否值得跨步记忆已切换的 `/v1/responses` 协议以减少重复 400 探测，留待后续单独评估与开优化 PR。 |
