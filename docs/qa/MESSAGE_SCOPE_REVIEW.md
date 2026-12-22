# 消息变量与 TavernHelper/MVU 脚本作用域只读审查

审查基线：`9086ef1`
范围：COMP-1 消息写入被误当会话写入的途径；COMP-4 跨局迟到操作界定；独立消息变量在候选/分支/无痕/回滚中的设计；TavernHelper/MVU 脚本权限范围。
性质：只读审查，不改程序、不放宽接口、不跑测试；以下「已有证据」列出的是既有源码与既有回归断言，**本次没有重新执行**。

## 1. 当前行为

### 1.1 数据模型

- 会话只有一个实时变量文档：`sessions.vars_json`（正式局 SQLite；无痕局为内存 `ephemeralEntry` 的等价字段）。所有 `getVariables()`、`Mvu` 当前数据、HUD、工具 `update_vars` 和账本都以它为事实来源。
- 回合快照放在 `turns.state_json`：生成回合带 `preVarsJson`、`postVarsJson` 与 `swipes[].postVarsJson`；用户楼和开场白没有 `postVarsJson`。它是「截至该楼的整份会话变量快照」，不是独立于会话变量的消息变量文档。
- `session_var_events` 账本只有 `session_id/turn_id/source/reason/patch_json/before_json/after_json`，没有作用域、消息 ID、候选索引、执行代次字段；无痕局在内存追加同类事件。

### 1.2 读消息作用域

`internal/webui/static/sandbox-bridge.js:222-243` 的映射：

- `getVariables({type:'message', message_id})`、`getvar(..., {type:'message'})`、`Mvu.getMvuData`、`Mvu.getMvuVariable` 读 `snapshotVarsForMessage`，结果是该楼**当前选中候选**的 `postVarsJson` 深拷贝。
- `message_id` 默认/`'latest'` 取最后一个非 system 回合；负数按从尾部倒数；越界抛错。
- `getChatMessages` 的 `data`/`swipes_data` 同样返回整份 `postVarsJson` 历史快照。
- 开场白楼（floor 0）与用户楼没有 `postVarsJson`，读消息变量得到 `{}`；这不是空的消息变量库，而是「未生成回合快照」的占位结果。
- 历史快照与当前会话变量可以不同：登录、重载、回滚后，读旧楼仍然得到当时的快照，读 `getVariables()` 得到实时会话变量。

### 1.3 写消息作用域

- 前端桥已明确拒绝一部分消息写入：`rejectMessageWrite` 只检查 `option.type === 'message'`。覆盖 `replaceVariables`、`insertOrAssignVariables`、`insertVariables`、`deleteVariable`、`updateVariablesWith`、`replaceMvuData` 以及包装它们的 `Mvu.replaceMvuData`/`replaceCurrentMvuData`。
- **未被同一拒绝覆盖的路径（可能误当会话写入）**：
  1. `Mvu.parseMessage(text, oldData)`（`sandbox-bridge.js:344-366`）：只把 `oldData` 当解析输入，最后调用 `window.Mvu.replaceMvuData(base)`，没有 `type:'message'`。因此拿旧楼文本和旧楼数据调用 `parseMessage`，会把旧楼状态写进当前会话变量；拿它处理当前回复时写入的也是会话变量，而不是目标消息。`Mvu.getMvuData` 读到的是快照，`parseMessage` 写回的却是会话层，读/写不是同一作用域。
  2. `Mvu.replaceMvuData(next)` 不传 option 时直接写会话变量；上游若把省略 option 视作默认消息作用域，这里会相反地写会话层，需要按锁定版本核对。
  3. option 类型校验是「精确等于 `'message'` 才拒绝」，拼写错误、大小写差异或自定义 `{scope:'message'}` 都会落到会话写入分支；反过来，`getvar` 里 `{scope:'message'}` 也不被识别为消息作用域。
  4. **Go 侧 EJS/宏路径完全绕开前端拒绝**：
     - `internal/lorevm/lorevm.go:672-750` 的 `resolveScopeRoot` 只区分 `global`/`cache`/其他，`scope:'message'` 落回 `c.variables`（会话变量）；`getMessageVar` 读会话 `stat_data`，`setMessageVar` 实际调用 `setvar(...,{scope:'message'})` 写会话变量并标脏。
     - `internal/agent/engine.go:662-666` 在回合结束把 EJS 修改过的 `varsMap` 提交进会话变量（无痕局同一路径），脚本不会收到「消息变量不支持写入」的拒绝。
     - `internal/macros/macros.go` 的 `{{get_message_variable::...}}` 只读 `env.Vars`（会话变量）；`{{setvar}}` 等也只改会话变量。
  5. `Mvu.data`/`Mvu.variables` getter 返回实时的 `window.__ptVars` 本体（非拷贝），脚本直接改字段会污染本地变量对象，并在下一次任何变量写入时把旁路修改一并提交；`replaceVariables` 只挂在 `pi-tavern-vars` 上行，不携带目标消息就一律按会话变量提交。

结论：当前「消息作用域只读」只在前端部分 API 上成立；存在 `Mvu.parseMessage`、EJS `setMessageVar`、宏以及未显式/错误 option 的写入会落到会话变量，属于 COMP-1 所述「已知不支持的消息写入被别的途径误当会话写入」。

### 1.4 跨局迟到操作的现有界定

浏览器桥的现状（`internal/webui/static/app.js:1002, 3170-3232`）：

- 只接受 `e.origin === 'null'` 且 `contentWindow` 对应当前仍有效的 canvas/inline/script-host frame 的消息；切换会话会 `generation++` 并重建宿主 frame，旧 frame 不再被 `frameIsCurrent` 接受。
- 事件到达时捕获 `reqSessionId`、`reqGeneration`；所有异步续写 fetch 后检查 `stillCurrent()`，会话或代次变了就丢弃乐观更新/完成刷新；持久化函数还会把请求绑到旧 `sessionId`，但仅在发请求前检查。
- 既有回归用「切换后旧脚本定时器才触发 `setVariables`」验证迟到写被拒；切换/分支/删除后旧回调也不会污染新会话 UI。
- `pi-tavern-set-msgs` 在回包日期相对当前仍有效时处理；`pi-tavern-create-msgs`/`delete-msgs` 等也先过当前 frame/session 检查。

**缺口**：这些检查都是「事件进入宿主时」和「响应回来时」的浏览器内存守卫，不是服务端提交守卫。一个在切换前已经发出、切换后才完成的 HTTP 写请求仍会写入旧会话；例如 `persistVariables` 的 API 已在途中、或 `persistLoreOverrides` 已 `fetch`、或 `set-msgs` 循环中切换。`generation` 仅存在内存，重载归零；服务端虽有 `state_revision`，但这些桥接口不携带也不校验预期 revision/epoch。多标签页或同时打开的客户端共享数据目录时也没有冲突保护。

### 1.5 脚本权限范围现状

`app.js:3164-3223`：

- `sandboxed` 策略下，canvas/inline frame 只能发 `BRIDGE_UNTRUSTED_ALLOWED`：变量、停止、toast、storage、relay-event、inline-height、pointermove。
- **script-host 被豁免白名单**：卡片全局脚本（`script-host`）在 `sandboxed` 策略下仍可调用 `pi-tavern-create-msgs`、`set-msgs`、`delete-msgs`、`worldbook-update`、`slash`、`send`、`trigger`、`generate-raw` 等全部变更动作；唯一额外限制是生成类动作 8 次/分钟限流。既有回归明确把「sandboxed 下 script-host 可建楼、改世界书、异步写变量」当作通过条件。
- 来源标记仅按 frame 角色记录（`script-host`/`canvas-frame`/`inline-frame`）和类型，没有脚本 ID、能力授权、用户确认或可撤销的 capability token；同一 host iframe 内共用 `window`，多脚本的 `getScriptId` 之类全局状态互相覆盖。
- 权限拒绝有内存审计和中文 toast，但 `cardScriptPolicy` 是每个事件读取当前设置，切换策略不会卸载已挂载的旧 frame，也不取消已在运行的定时器/已发出的异步请求；没有运行时撤权入口来使旧回调、旧请求失效。

## 2. 已有证据（源码/既有回归断言，本次未重跑）

| 项 | 位置 | 能证明什么 |
| --- | --- | --- |
| 合成咖啡卡消息变量回归 | `scripts/browser-regression.py:270-735` | `getVariables` 读会话/指定楼；`Mvu.getMvuData` 默认/最新/负数索引取快照；无 `postVarsJson` 的楼层返回 `{}`；`replaceVariables(...,{type:'message'})` 和 `Mvu.replaceMvuData(...,{type:'message'})` 被拒；手动改会话变量不污染旧楼快照；重载后快照仍在 |
| 迟到写回归 | `scripts/browser-regression.py:671-690` | 新脚本宿主挂载前旧定时器触发写、或切换后才触发写时，会话 A/B 变量不变 |
| 分支/旧候选回归 | `scripts/browser-regression.py:950-1015` | 旧候选点击被服务端以 409 拒绝并提示先建分支；分支后来源隔离 |
| 脚本沙箱策略回归 | `scripts/browser-regression.py:945`（`PASS script host message bridge in sandboxed policy`） | sandboxed 下 script-host 建楼、改世界书、写变量属于当前被接受行为 |
| EJS 消息变量共享会话根 | `internal/lorevm/lorevm_test.go:48-75`；`lorevm.go:672-750` | `getMessageVar` 读的是 `Vars`（会话变量）；没有 `setMessageVar` 被拒绝的断言 |
| 宏读取 | `internal/macros/macros_test.go:22-29`；`macros.go` | `{{get_message_variable}}` 读取 `env.Vars`；没有消息作用域写入测试 |
| 账本 | `internal/store/vars_events.go`、`internal/webui/server.go:1326-1340` | 独立 `POST /api/sessions/vars` 先更新 `sessions.vars_json`，再单独 `RecordVariableEvent`，两步不在同一事务里；账本无作用域/候选字段 |

## 3. 证据缺口

1. 没有覆盖 `Mvu.parseMessage`（旧楼/当前楼）、其他 `insert*/delete*/updateVariablesWith` 消息 option、未知 option、`{scope:'message'}`、`Mvu.data` 直接变异后再提交的回归。
2. 没有 EJS `setMessageVar`/`{{set_message_variable}}` 的拒绝或落库行为测试；现有测试只验证读。
3. 没有「请求已在途、切换会话后才完成」的负向回归：现有迟到测试在事件进入前就切换，未验证服务端提交层拒绝旧 epoch/session。
4. 没有 `create-msgs`/`set-msgs`/`delete-msgs`/`worldbook-update`/`send` 的迟到与部分提交回滚测试；`set-msgs` 多楼循环中途切换会留下前几楼已写入。
5. 没有运行时撤权（改策略、撤脚本、关面板、重开）后旧回调/旧请求无副作用的负向测试；沙箱审计只存在内存 `window.__ptBridgeAudit`，不落库。
6. 没有多窗口/多标签页同一数据目录并发写同一会话的版本冲突测试。
7. 没有消息级独立变量库的候选、分支、无痕转正、回滚、重启测试（因为尚未实现）。

## 4. 拟议设计（待批准，不随本次审查实施）

### 4.1 作用域分层与命名

建议明确三层，互不冒充：

- **chat/session 变量**：继续由 `sessions.vars_json` 唯一承载实时剧情状态、工具/HUD/账本和 `/api/sessions/vars/rollback`。
- **历史快照**：`postVarsJson`/`swipes[].postVarsJson` 保留为只读审计快照，仅供 `getChatMessages` 和诊断，不再当作「消息变量库」。任何写入请求若目标是历史快照，返回明确错误，不落会话。
- **message 变量（新增，独立库）**：按 `(session_id, turn_id, swipe_index)` 存储的可写且可审计的独立文档；可选地从声明好的 seed 初始化（见 4.4），但不与 chat 变量自动双向合并，也不复制回历史快照。

上游对照（按公开 API 名称，不复制源码；实现前用锁定版本核对）：
- TavernHelper（JS-Slash-Runner）公开类型中的 `getVariables`/`replaceVariables` 等以 `{type:'message', message_id}` 表示楼层作用域，消息作用域与 chat/character/global 是不同的变量根；
- MagVarUpdate（MVU）公开 API `Mvu.getMvuData`/`replaceMvuData`/`parseMessage` 接收同样的 message option，用于目标楼层的 `stat_data`；
- SillyTavern 上游本身按 global/character/chat 等作用域组织变量，消息级作用域是扩展层语义，不能默认退回 chat 根。

### 4.2 持久化与事务

两种落点，建议采用 A：

- **A（推荐）独立表 + 事件表**：正式局新增 `turn_message_vars(turn_id, swipe_index, vars_json, revision, updated_at, PRIMARY KEY(turn_id,swipe_index))` 与 `message_var_events`（含 `session_id, turn_id, swipe_index, source, script_role, script_id, capability_id, before_json, after_json, created_at`）；无痕局用同构内存 map。每条写入必须在一个事务里完成「校验目标与 revision → 更新 → 记事件 → 推进会话/消息 revision」，失败整体回滚，避免当前会话变量写与账本分两步的裂缝。
- **B（轻量）塞进 `turns.state_json`**：利用 fork/delete/swipe 对 state_json 的既有复制路径，改动小；但每次消息变量写都要重写整个 state_json，难做独立 revision/CAS 和审计查询，容易与回合并发提交冲突。若选 B，至少把 per-message revision 和建议写入放进同一个 state_json 事务，不得绕过回合锁。

无论 A/B：
- `ForkSession` 在复制保留回合时为每个候选索引复制独立消息变量（新 turn id 新行），来源与分支互不污染；分支只继承分支点可见状态，后续源局修改不影响分支。
- `DeleteTurn`/截断在同一事务级联删除被删回合的所有候选消息变量；保留楼的消息变量不变。
- `SwitchTurnSwipe`/`ReplaceTurnSwipes` 原子切换「实时会话变量 + 当前选中的消息变量视图」，新候选不带旧候选的消息变量。
- 无痕转正（promote）在同一事务复制回合、选中候选和全部/可见候选消息变量；失败不得只转正文不转变量。无痕局不得触达正式表。
- 重载从持久层恢复消息变量；不依赖浏览器 `window.__ptVars` 或内存 `frameStorageMap`。

### 4.3 API 语义与拒绝面

- 统一解析变量作用域：`option` 必须显式解析为 `chat` 或 `message`（保留上游缺省行为时需写入契约，并确认与锁定版本一致）；**未知 type/scope 直接报错**，禁止落入 chat 写分支。
- 实现独立消息变量后：
  - `getVariables({type:'message',message_id})` 只返回该楼选中候选的消息变量文档；历史快照改走单独字段/API（例如 `getChatMessages` 的 `data`），两者都保留但不得互相冒充。
  - 写 `message` 只更新目标 `(turn_id, swipe_index)` 的消息变量，并校验目标存在、消息 revision、会话 epoch 和脚本能力；写失败返回结构化错误（`stale_target`/`readonly_snapshot`/`capability_denied`），不静默改会话变量。
  - 若暂不实现独立库，则所有消息作用域写入（含 `Mvu.parseMessage`、`Mvu.replaceMvuData` 缺省/消息 option、EJS `setMessageVar`、宏）必须在各入口一致拒绝并回传错误；不允许只在浏览器桥部分拒绝。
- `Mvu.parseMessage(text, oldData, target)` 必须带显式目标语义：解析旧楼文本不得写入当前会话；旧楼数据是历史快照时只能回放/预览，不能静默提交到 chat。
- EJS/宏在提示词渲染阶段没有「当前回合行」概念时，不得默认写会话变量；要么把渲染绑定到明确的回合上下文并将变更暂存到该回合提交事务，要么显式报错。

### 4.4 候选、分支、无痕、回滚语义（需拍板的点）

- **初始化 seed**：新助手回合/新候选的消息变量初始值三选一：① 空文档；② 复制上一选中候选的消息变量；③ 复制回合前会话变量（`preVarsJson`）。MVU/状态栏卡片通常期望新楼一开始就是上一楼完整状态，②更接近每楼独立状态；若选③则每楼都是会话状态副本。建议选②并在回合提交事务中固化 seed 规则，同时明确 MVU 的 `stat_data` 是留在 chat 层还是同步到 message 层（推荐：chat 为实时事实来源，message 层只存脚本显式声明的楼层数据；若为兼容 MVU 选择同步，则同步必须由同一事务完成并审计，不能双向隐式合并）。
- **候选**：候选索引是消息变量主键的一部分；切候选只切换选中候选的视图与实时会话变量，不读写其他候选。重生成新候选按同一 seed 规则建立，不继承被放弃候选的写入。
- **分支**：分支点为用户楼时，以该楼可见状态（含前序消息变量与选中候选）为基；复制后分支独立写，源局不因分支后续操作变化。共享的卡级事实/全局变量仍走各自的单实例存储，不混入消息变量。
- **无痕**：与正式局同一套键与事务路径；不写正式 `turn_message_vars`/事件表；转正时才在同一事务落正式表；未转正前无痕内写入不产生任何正式可检索痕迹。
- **回滚**：chat 回滚只改 chat 变量并追加 chat 事件，不改写各楼消息变量（保持历史快照与楼层事实）；消息变量需要独立的楼层回滚接口，回滚本身也记 `message_var_events`，只作用于指定 `(turn_id, swipe_index)`，并携带预期 revision，过期则拒绝。UI 需明确区分「变量回滚」与「整局回档」，避免用户误以为会话回滚会重写旧楼。
- **手动编辑/删除**：编辑楼层正文默认保留该楼消息变量（或要求用户确认后按 seed 重建，作为产品决策）；删除/截断按 4.2 级联删除，不留孤儿行。

### 4.5 跨局迟到操作与撤权（COMP-4 建议）

定义：**迟到操作** = 在会话 A 的代次/eval 内产生、但到达提交点时会话已切换、重载、分支、删除、候选变更、权限撤销或目标 revision 变化的任何副作用请求（包括变量写、世界书覆盖、建/改/删楼、发送、触发生成、脚本存储/事件）。

建议边界：

1. **服务端提交守卫**：每个变更请求携带 `expectedSessionId`、`sessionEpoch`、`expectedStateRevision`（以及消息写的 `turnId/swipeIndex/messageRevision`）；服务端在事务内比较，不匹配返回 409 且零副作用；不能只靠浏览器 `stillCurrent()`。桥事件派发的每条 mutate 请求都带这组前置条件；多步操作（`set-msgs`/`create-msgs`/`delete-msgs`）作为单次事务或显式返回逐项结果并支持整体回滚。
2. **代次持久化与刷新**：`generation` 不只放内存；会话切换/重载生成新的 epoch 令牌，旧请求即使网络回包也不再被采用。建议 HTTP 层对同一会话提供 revision CAS，覆盖多标签页和独立客户端。
3. **撤权**：脚本权限做成一次性/可失效能力（绑定 session、frame 实例、脚本 ID、角色、权限集）。策略变更、切换会话、关闭脚本宿主、删除脚本或显式撤销时递增撤销 epoch，后端拒绝旧 capability；前端同时移除旧 iframe/取消定时器/中止未完成的 AbortController，并在 `__ptBridgeAudit` 之外落可查询审计（至少记录时间、会话、脚本、动作、结果）。在途 HTTP 由第 1 条兜底。
4. **权限范围收窄**：script-host 目前绕过 `BRIDGE_UNTRUSTED_ALLOWED`，等于把卡片脚本当完整宿主权限。按 SECURITY_MODEL「卡内容不是权限」，应把建/改/删楼、世界书覆盖、发送/触发等列为显式能力，仅在所需场景按策略授予或要求用户确认；至少要求「脚本不能改历史楼/快照、不能跨会话、不能无上限触发生成」。这会改变现有 `PASS script host message bridge in sandboxed policy` 断言的预期，需与产品/安全一起拍板，不能由实现方静默放宽。
5. **事件/存储绑定**：`pi-tavern-storage` 当前只写内存 `frameStorageMap`（重载丢失，按 active id 分桶），应明确是否要持久化到会话级隔离存储并纳入 epoch 校验；`pi-tavern-relay-event` 只允许当前会话 frame 转发，不跨会话广播。

### 4.6 建议的验收用例（实现时）

- 负向：`Mvu.parseMessage(旧楼文本, 旧楼数据)`、缺省 option/未知 option/`{scope:'message'}`、EJS `setMessageVar`、宏写入在未支持时全部被拒绝且会话变量与账本不变；实现独立库后各入口只改目标楼候选，不影响 chat 和兄弟候选。
- 候选/分支：A 楼候选 1/2 各写不同消息变量，切换后互不可见；从楼 T 分支后源局与分支互写隔离；删除/截断后无孤儿消息变量；用户楼分支基正确。
- 无痕：无痕内消息变量写不落正式表；转正后完整保留；转正失败无半截数据。
- 回滚：chat 回滚不改消息变量；消息变量回滚只改目标楼、记事件；过期 revision 回滚被拒且无事件。
- 迟到/撤权：请求在途时切换/重载/删楼/切候选/撤权，服务端 409 无副作用；`set-msgs` 中途失败整体回滚；撤权后旧回调与旧 capability 均不可用，无关会话正常 RP 不受影响。
- 权限：script-host 变更动作获批正对照与拒绝负对照；审计记录不含本机绝对路径等敏感信息。

## 5. 需决策的事项

1. 短期是否先按 COMP-1 把 EJS `setMessageVar`、`Mvu.parseMessage`、缺省/未知 option 统一改为「明确拒绝」，再排期独立消息变量库？（建议：是。）
2. 若建设独立消息变量库，选 4.2 的 A（独立表+事件）还是 B（state_json 扩展）；以及 4.4 的 seed 规则与 MVU `stat_data` 的层归属。
3. COMP-4 是否允许收窄 script-host 的建楼/删楼/世界书覆盖/发送权限；现有回归断言的预期需要同步更新。
4. 撤销能力、服务端 epoch/revision 校验是否作为本轮跨局边界的一部分，还是单列后续提交。
