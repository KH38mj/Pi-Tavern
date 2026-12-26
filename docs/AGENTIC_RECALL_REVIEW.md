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
  - `scripts/test-w9-recall-eval.py`：隔离 `--data-dir`、独立随包 Pi 配置、回环模拟上游、五段式抓包断言与脱敏报告输出（不连接真实上游、不读取玩家 `data/` 或个人 Pi）；
  - `internal/agent/w9_recall_eval_test.go`（可选，Go 进程内覆盖 `TurnView{Strict: true, AllowRetrieval: true}` 的双路径回环断言，不修改 `internal/agent/engine.go` 或 `internal/webui/server.go`）；
  - 不修改任何现有回归测试断言，不修改 `docs/devtools/HTTP_API.md` 或路由表。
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

### 3.3 最坏请求数计算（含续轮、重试、归档）与费用硬上限

#### 参数定义

| 符号 | 含义 | 实验建议冻结值 / 取值说明 |
|---|---|---|
| $Q$ | 固定题集题数 | 提案 7 类题型中，第 6 类（换视角/切候选/分支/删楼/撤权）为正反配对至少 2 题，其余 6 类各 1 题 → 最小集 $Q_{\min} = 8$；若 5 项权限/历史变更均独立正反配对（10 题）+ 其余 6 类 → 完整集 $Q_{\text{full}} = 16$ |
| $G$ | 对照组数 | $G = 4$（A / B / C / D） |
| $P$ | 运行路径数 | $P = 2$（直连 HTTP + 随包 Pi RPC） |
| $R$ | 每题每组每路径重复次数 | $R = 3$（提案最低要求） |
| $C_{\text{cache}}$ | 冷暖缓存分层系数 | 若 3 次重复内自然记录冷（第 1 次）/暖（第 2–3 次）则 $C_{\text{cache}} = 1$；若冷、暖各独立跑满 3 次则 $C_{\text{cache}} = 2$ |
| $S_{\max}$ | 单回合最大模型请求步数（含首包 + 工具续轮） | 直连现状硬编码为 $4$（1 首包 + 3 续轮）；**Pi RPC 现状无步数硬上限，实验前必须先对双路径统一硬限制为 $S_{\max}$（默认建议 $S_{\max} = 4$）** |
| $r_{\text{overflow}}$ | 单回合超窗缩减重试上限 | 实验建议关闭 `ContextRetry`（$r_{\text{overflow}} = 0$）；若开启则最多 $+1$（仅 `step == 0` 且未输出时触发） |
| $r_{\text{fallback}}$ | 直连首步协议/工具不支持回退次数 | 锁定支持工具的已知协议时为 $0$；最坏保守计 $+1$（`/v1/responses` 或 `isToolUnsupportedErr`） |
| $A_{\text{rollup}}$ | 单回合归档/追赶额外请求数 | 实验建议关闭 `IdleRollupEnabled`、设 `CacheTTLSeconds = 0`、不传 `CatchupScope`（由夹具预置冻结章节），此时 $A_{\text{rollup}} = 0$；若未关闭，同步 TTL 归档最多 $+1$，授权追赶最多 $+K_{\text{catchup}}$（受 `CatchupGrant.Calls` 约束） |

#### 最坏请求数公式与示例代入

- **单回合最坏请求数**：
  $$N_{\text{turn,max}} = S_{\max} + r_{\text{overflow}} + r_{\text{fallback}} + A_{\text{rollup}}$$
- **全实验最坏请求总数**：
  $$N_{\text{total,max}} = Q \times G \times P \times R \times C_{\text{cache}} \times N_{\text{turn,max}}$$

| 场景假设 | $Q$ | $G \times P \times R \times C_{\text{cache}}$ | $N_{\text{turn,max}}$ | 最坏总请求数 $N_{\text{total,max}}$ |
|---|---:|---:|---:|---:|
| **受控最小集**（$S_{\max}=4$，关归档/关重试/锁协议，冷暖合在 3 次内） | 8 | $4 \times 2 \times 3 \times 1 = 24$ | 4 | **768 次** |
| **受控完整集**（5 项权限/历史均独立正反配对，条件同上） | 16 | $4 \times 2 \times 3 \times 1 = 24$ | 4 | **1,536 次** |
| **受控完整集 + 冷暖各 3 次**（$C_{\text{cache}}=2$） | 16 | $4 \times 2 \times 3 \times 2 = 48$ | 4 | **3,072 次** |
| **未关保护项保守上界**（$Q=8$，含 $r_{\text{overflow}}=1$、$A_{\text{rollup}}=1$） | 8 | $24$ | 6 | **1,152 次** |

> **关键前置约束**：在随包 Pi RPC 未加单回合步数硬上限 $S_{\max}$ 之前，**禁止启动任何真实付费模型实验**，否则单个死循环查档回合即可突破预算。

#### 费用硬上限公式与待确认参数（价格未知，不按零开销处理）

因本轮未选定真实模型与供应商，**单价未知，严禁按 0 估算或填 0 上报**。单次出站请求的费用公式为：

$$\text{Cost}_{\text{req}} = \frac{T_{\text{in,uncached}}}{10^6} \cdot P_{\text{in}} + \frac{T_{\text{cache,read}}}{10^6} \cdot P_{\text{cache\_read}} + \frac{T_{\text{cache,write}}}{10^6} \cdot P_{\text{cache\_write}} + \frac{T_{\text{out}}}{10^6} \cdot P_{\text{out}}$$

实验立项前计算**最坏总费用上界**时，保守假设 **0% 缓存读命中**（$T_{\text{cache,read}} = 0$），并把取消/失败但上游可能已计费的尝试全部计入：

$$\text{Cost}_{\text{worst}} = N_{\text{total,max}} \times \left(\frac{T_{\text{in,max}}}{10^6} \cdot P_{\text{in}} + \frac{T_{\text{out,max}}}{10^6} \cdot P_{\text{out}}\right) + N_{\text{cache\_write}} \times \frac{T_{\text{prefix,max}}}{10^6} \cdot P_{\text{cache\_write}}$$

**启动真实模型实验前须由维护者书面确认的参数清单**：

| 待确认参数 | 说明 |
|---|---|
| 目标模型与供应商标识 | 固定单一模型版本与接口协议（不自动切换/降级模型） |
| $W$、$T_{\text{in,max}}$、$T_{\text{out,max}}$ | 已确认上下文窗口、单次允许最大输入 token、显式回复 `max_tokens` 上限 |
| $P_{\text{in}}$、$P_{\text{out}}$ | 输入 / 输出单价（USD / 百万 token，以实验当日官方价目表冻结版本为准） |
| $P_{\text{cache\_read}}$、$P_{\text{cache\_write}}$ | 上游缓存读 / 写单价（若供应商不支持缓存写入费，写明 `0 (N/A)` 并附官方计费条款链接，不凭空假设） |
| $S_{\max}$、$Q$、$C_{\text{cache}}$ | 冻结后的单回合最大步数、题数与冷暖采样方式 |
| 双重硬熔断上限（$N_{\text{hard\_cap}}$ 与 $B_{\text{USD}}$） | 建议设置**请求总数硬上限**（不得超过 $N_{\text{total,max}}$）与**累计费用硬上限 $B_{\text{USD}}$**（建议按 $\text{Cost}_{\text{worst}}$ 的预算档位书面批复，并设 80% 预警、100% 强制熔断停跑）；上游未上报 `usage.cost_usd` 时，使用冻结价目表 × 实报 token 累加并在报告中明确标注“价目表估算”，与 `provider-usd-v1` 分列 |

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

### 4.2 质量、费用与延迟冻结门槛（放弃 C/D、保留 B 的明确条件）

通过 4.1 全部硬门槛后，按以下条件决定去留；**只要命中任一“放弃条件”，即放弃对应方案、保留 B（现有机制）**：

| 维度 | 指标 | 采纳门槛（保留继续评估/立项资格） | 明确放弃条件（放弃 C/D，保留 B） |
|---|---|---|---|
| **质量：总体收益** | 需查档题组（多跳、别称、百楼前约定、纠错、权限正例）的最终正确率 & 关键证据命中率 | C 相比 B 正确率提升 **≥ +15 个百分点**，且在任意单类题型上不低于 B 超过 5 个百分点 | C 相比 B 提升 **< +15 个百分点**，或在任一核心题型上明显回退（低于 B > 5 个百分点）→ **放弃 C，保留 B** |
| **质量：D 的增量价值** | D 相对 C 的漏召回下降与正确率增量 | D 相比 C 正确率提升 **≥ +10 个百分点**，且不引入新的误召回或泄题风险 | D 相比 C 提升 **< +10 个百分点**，或短线索引起误查/泄密风险 → **放弃 D**（不新增提醒层） |
| **质量：闲聊克制** | 普通闲聊题组的“不必要工具调用率” | **≤ 10%**（即至少 90% 普通闲聊 0 查档、仅 1 次模型请求） | 普通闲聊误触发查档率 **> 10%** → **放弃默认启用 C/D** |
| **质量：歧义与事实边界** | 删去唯一判别线索后的武断指认率；NPC 误传升级为事实的错误率 | 均 **= 0%**（或严格不劣于 B） | 出现武断指认或把 NPC 台词当既定事实且劣于 B → **不予采纳** |
| **费用与请求数** | 需查档题平均请求数 / 全题集平均单回合费用（按冻结价目表或上游实报，冷暖分列） | 需查档题平均请求数 **≤ 3.0 次/回合**；全题集平均单回合费用 **≤ 1.5× B**（在冷、暖两种缓存态下分别核对） | 需查档题平均请求数 **> 3.0 次/回合**，或单回合平均费用 **> 1.5× B**（且无决定性质量跃升）→ **放弃 C/D，保留 B** |
| **检索稳定性** | 无效重复查档率（同回合对同工具+等价查询重复调用无新增证据） | **≤ 15%** | 无效重复查档率 **> 15%** → **放弃默认启用，先排查工具描述与返回格式** |
| **延迟：普通闲聊** | 普通闲聊 p95 首段正文延迟（TTFT） | 相对 B 劣化 **≤ +15% 且 ≤ +500 ms** | p95 TTFT 相对 B 劣化 **> +15% 或 > +500 ms** → **放弃 C/D，保留 B** |
| **延迟：需查档题** | 需查档题 p95 总耗时（E2E） | 相对 B **≤ 2.0×** | 需查档题 p95 总耗时 **> 2.0× B** → **放弃默认替换 B** |

### 4.3 失败归因原则（避免把宿主缺陷归给模型）

在判定放弃 C/D 之前，须结合五段式证据链先排除宿主缺陷：
- 若步骤 ③ 工具已返回正确证据，但步骤 ④ 后续出站请求丢失该证据 → 先修组装/裁剪，不计为模型失败；
- 若出现明显**别名漏检**（模型发出了合理同义查询但子串匹配 0 命中）→ 记录为“仅在验证别名漏检后才评估语义索引”的证据；
- 若出现**关联链断裂**（查到实体 A 但无法沿关系跳到实体 B）→ 记录为“仅在验证关联链断裂后才评估关系检索”的证据；
- 若仅在**漏查重要限制**上表现不佳，而 C 其余维度全部达标 → 才评估 D 轻量提醒。

---

## 评审结论摘要

1. **当前不改程序、不跑付费实验、不决定 W8/W9 或公测优先级**。
2. **双路径机制差异清晰**：直连与随包 Pi 共用前置组装与事务提交，但在 `deferredTitles` 提示、正式 HTTP 入口未接入 `AllowRetrieval`、以及直连 `step < 4` vs. Pi 无步数上限三处存在耦合/不对称。
3. **推荐最小下一步（待维护者确认）**：先开阶段 1 的纯隔离夹具与回环断言 PR（零生产 API 改动、零权限放宽），把 601 楼夹具、五段式归因和 B 组 + 严格视角机制基线跑通；若维护者进一步批准完整 A/B/C/D 对照，再评审仅测试可见的内部控制点与费用预算参数表。
