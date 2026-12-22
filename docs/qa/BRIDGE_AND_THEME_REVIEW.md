# 卡片桥信任边界与 THEME 视觉包合同评审

独立复核对象：提交 `3df1205`、`6b79ddd`、`e6f548c`、`48050f9` 以及当前 worktree HEAD `375a0c6`（分支 `pi-subagents/review-4c94c51-5e66-s0-t0`）。只使用隔离数据目录、合成卡、回环模拟和静态代码核对；未使用私配置、真实存档、原卡、凭证或外部模型，未改动程序与路线图。

本文件不是实现交付：THEME-1 仅有合同草案，仓库内尚无 `/api/settings/palettes` 或视觉包加载器；THEME-2 尚未开工。

## 1. 本次实际执行的验证

| 命令 | 结果 | 说明 |
|---|---|---|
| `python scripts/test-bridge-policy.py` | 通过 | 输出 `{"ok":true,"suite":"COMP-4 bridge policy live regression","mode":"headless-edge",...,"failures":[]}`；只走合成卡与本地回环，驱动真实设置 UI、脚本宿主和内嵌面板 |
| `go test -count=1 ./internal/lorevm` | 通过 | 覆盖 `TestEJSSetMessageVarAndExplicitMessageScopeWritesRejected`、`TestEJSMessageScopeReadsAndAllowedScopesPreserved`、`TestEJSUncaughtMessageWriteRejectedWithoutMutation` |
| `git show` / 源码核对 | 完成 | 对四个提交与 `internal/webui/static/app.js`、`bridge-policy.js`、`sandbox-bridge.js`、`internal/webui/server.go`、`internal/store/vars_events.go` 逐项对照 |

未执行：`scripts/browser-regression.py`（COMP-1 的 `3df1205` 用例）、全量 `CGO_ENABLED=0 go test -count=1 ./...`、桌面 WebView2、真实模型或真实老卡。

## 2. 已证实的信任边界行为

- **来源与角色校验（`e6f548c`、`48050f9`）**：父页面只接受 `e.origin === 'null'` 且 `e.source` 对应当前会话/代次的受控 iframe；脚本宿主、画布帧、内嵌帧角色由来源窗口决定，不能由消息自报。过期帧或切局后的帧不匹配 `frameIsCurrent`，直接丢弃。
- **默认受限策略**：`settings.cardScriptPolicy` 非 `trusted` 时，付费 LLM 能力（`send`、`trigger`、`generate-raw`、`/trigger`、`/continue`、`/send`、`/sendas`）只在策略层被拒绝并固定审计，不会发往上游；独立实测确认受限模式 `lab.mock.requests` 无增长。策略与执行器共用 `bridge-policy.js` 的 `slashGeneration`，管道/连续命令按同一结果判定。
- **本地能力保留**：受限模式下脚本宿主仍可做本局消息 CRUD、写本局变量、改世界书覆盖、更新脚本按钮；内嵌面板可写本局变量但不能改世界书（既有测试正反对照通过）。这符合兼容目标，但属于有意的授权范围，见下节风险。
- **撤权与跨局**：保存设置切回受限时本地策略立即收紧、`policyRevision` 自增并清掉 400ms 隐式触发定时器；已经排队的延迟回调在触发前重新核对代次与策略；跨会话的 400ms 隐式触发未打到上游。这些由 `test-bridge-policy.py` 合成场景证实。
- **审计脱敏**：`auditType` 把不在固定白名单中的类型折叠为 `unknown`；`detail` 为固定短标签；测试确认消息正文、`SECRET-*` 标记和伪造类型字符串未进入审计条目。审计条目字段固定为 `time/sessionId/role/type/capability/detail`。
- **消息作用域只读（`3df1205`、`6b79ddd`）**：沙箱桥在写入前统一拒绝 `scope/type=message`、`message_id/swipe_id/swipe_index` 及混合或未知作用域，`Mvu.replaceCurrentMvuData`、`Mvu.parseMessage` 先抛错；没有本地乐观写入或父级消息。EJS 侧 `setvar/delvar/incvar/decvar/addvar/insvar` 共用 `rejectUnsupportedWriteScope`，数组/对象/`addvar` 路径在读取前拒绝，测试确认失败后无部分变更。显式消息读取和 `local/chat/global/cache` 写入保持。

## 3. 已证实但仍存在的风险与缺口

以下均由当前源码或实测直接推出，是否需在下一提交修复由主线决定；本次未改代码。

1. **受限模式下内嵌帧可整包改写本局变量（设计内，但缺额度与形状校验）**：`app.js` 的 `pi-tavern-vars` 对 `inline-frame/canvas-frame` 允许写入，载荷上限 512KB，没有单次操作费率；写入经 `/api/sessions/vars` 记入账本（`server.go:1312`），但未检查 `d.vars` 必须是普通对象（`Array.isArray` 未排除），`beforeJSON == ""` 时不记账本事件。卡片/模型生成的内嵌 HTML 脚本只要在当前消息帧内即可反复改写整局变量；账本可回滚，但不是写入前授权。模型回复正文若带内嵌脚本，同样落在这一路径上。
2. **脚本宿主在受限模式下仍有本局持久副作用**：`pi-tavern-create-msgs`、`set-msgs`、`delete-msgs`、`worldbook-update`、`slash` 的非生成命令（`/setinput`、`/echo`、`/setvar`）都被允许。测试确认这保证了兼容；但同局内不受信任的内嵌帧可以通过 `pi-tavern-relay-event` 向脚本宿主投递任意事件名和参数，间接驱动这些本地写入。没有事件名白名单、跨帧来源声明或消息大小限制。
3. **内嵌帧可用的全局副作用未分级**：`BRIDGE_UNTRUSTED_ALLOWED` 中的 `pi-tavern-stop` 会直接中止正在进行的生成（`abortCtrl.abort()`）；`pi-tavern-toast` 显示任意宿主提示文本，可模仿沙箱拦截提示；`pi-tavern-storage` 无载荷上限且按 `active.id` 共享；`pi-tavern-pointermove` 可驱动脚本宿主命中探测。均属本机、本局范围，不能绕过 LLM 策略，但会影响用户正在进行的会话或误导界面提示。
4. **策略状态只在当前标签页内存中执行**：`cardScriptPolicy` 保存在服务端设置，但桥判定只依赖当前页面加载/保存后的 `settings` 对象。本页撤权已实测生效；同一浏览器其他已打开标签页若仍持有 `trusted` 设置快照，在重新拉取设置前可能继续按旧策略放行。本次未实测多标签页，代码中也未见策略变更的跨页广播。
5. **“已发出请求”不可撤回**：撤权能阻断浏览器后续桥消息、定时器与延迟回调，但已经通过 `fetch` 发到服务端的 `/api/turns`、`/api/agent/generate-raw`、`/api/sessions/vars` 等请求不会被取消；这与 `LEGACY_MATRIX.md` 记录的边界一致，不应把“撤权”宣传为事务回滚。
6. **审计只在内存**：`window.__ptBridgeAudit` 上限 300 条，仅当前页面生命周期内有效，刷新后丢失，也没有写入服务端的固定审计通道。当前测试验证的是页面内数组。
7. **EJS 读取作用域与桥不一致**：`lorevm.go` 的写路径严格拒绝消息作用域，但 `getvar`/`resolveScopeRoot` 对 `message` 或未知作用域仍解析到当前会话变量（不抛错、不读历史快照），而桥的 `getVariables({scope:'message'})` 返回候选/消息快照。老卡若用 EJS 旧别名“读消息变量”，会静默读到本局变量；`LEGACY_MATRIX.md` 已注明 EJS 旧读别名不是独立消息存储，但这一语义差异需要在兼容说明里保持显式。
8. **桥读取现在会对未知作用域抛错**：`sandbox-bridge.js` 的 `resolveVarScope` 把混合/未知作用域从“回退本局”改为抛错，`getvar/getVariables/getMvuData` 都受影响。这是收紧兼容面的行为变化；仓库内浏览器回归覆盖了 `bogus` 与混合情况，但未在本轮重跑，真实老卡是否传入过 `character/global/candidate` 等选项未知。

## 4. 未验证项

- 本轮只跑了 `test-bridge-policy.py` 与 `internal/lorevm` 定向测试；未重跑 `scripts/browser-regression.py`（含 `3df1205` 的 COMP-1 合同用例）、`test-ui-*` 及全量 Go 测试。
- 桌面 WebView2、真机断网、代理/时间行为、多标签页同开、服务端重启后的策略状态未实测。
- `browser-regression.py` 的 COMP-1 断言依赖合成“咖啡店”卡，不能证明所有第三方 MVU/TavernHelper 卡都不再依赖旧的消息作用域读写；真实老卡兼容只能由后续 B5 样本验证。
- 桥策略的合成测试只覆盖单会话主帧与一个内嵌面板；画布帧角色、多个内嵌帧并发、超大载荷上限边界（512KB/2MB/4MB/20000 字符）未逐项实测。

## 5. THEME-1 合同评审（仅合同，未实现）

合同范围本身合理：单文件、纯数据、严格 JSON、无路径/CSS/HTML/JS/URL/外部资源、只叠加经典深浅两色、偏好独立于卡、最多 12 包、修改接口带 revision 和 409。它把第三方视觉影响限制在两个颜色 token 上，明显小于 THEME-2 的风险面。

### 5.1 实施前必须钉死的合同细节

以下是当前文字未闭合、实现时不同选择会直接改变行为的点，建议先补合同再写测试：

1. **严格 JSON 的重复键检测**：Go `encoding/json` 与浏览器 `JSON.parse` 都会静默取后者，无法拒重复键。必须对原始字节做 token 级检查（顶层对象与 `resources` 内层都要查，且拒绝尾随数据、非对象根、`NaN`/注释）。导入 UI 也要在解析前检查 BOM、大小与重复键。
2. **`apiVersion` 数字字面 1**：`1`、`1.0`、`1e0` 在通用 JSON 解码后都可能变成同一数值；若要求“数字字面 1”，需在原始 token 层校验，否则应在合同里明确放开。
3. **字节口径**：4096 字节是包的 UTF-8 原始字节数还是重新序列化后的字节数（含空格/键序）？POST 8192 字节是请求体原始字节还是含 JSON 外壳？建议都按原始请求/文件字节计，并明确返回超限错误，不回显内容。
4. **响应形状与错误码**：GET/POST 成功均“直接返回 state”，需明确没有 `{state:...}` 外层；失败时 HTTP 状态码（400/404/409/413/415/422）与 JSON 错误体最小字段（如 `{error:{code}}`），以及任何错误都不得包含原文、字段值或文件路径。`select`/`remove` 的目标 `id` 不存在时的状态码与是否改变 state 未定义；`remove` 删除当前包后 `active` 归空已有约定，`select` 不存在的 id 应维持原 state 并报错。
5. **失败不递增 revision**：应明确只有成功的 `install/select/remove` 才自增 `revision` 并整体返回新 state；失败请求不得推进 revision，避免客户端被迫重拉。
6. **并发与持久化**：`revision` 是乐观并发令牌；两个并发 POST 都带同一 revision 时必须只有一次成功。设置需原子写盘（临时文件+改名或等效）并在重启后保留 `revision/active/packs`；损坏时回退到 `state={revision:0,active:"",packs:[]}` 并保持可恢复，不能加载半截文件。
7. **`pack` 大小在 preview 也生效**：合同写包最大 4096 字节，`preview` 的 `pack` 也应满足同一上限与同一严格校验，而不只安装时检查；`preview` 不得产生任何写法或 revision 变化。
8. **颜色与对比度口径**：十六进制是否只接受 `#` + 6 位（大小写都合法，但保存时是否规范化需明确）；`4.5` 用 WCAG 2.x 相对亮度公式、不计四舍五入，边界值按未截断浮点比较，并明确 `dark` 对 `#1f1c19`、`light` 对 `#faf7f0` 的检查在服务端执行，不能信任客户端预览结果。
9. **名称与字符集**：`name` 长度按 Unicode 码点（非字节）还是 UTF-8 字节计？允许 U+4E00–9FFF 之外的中文扩展区会被拒绝，是否覆盖繁体常用字/异体字需确认；首尾空格拒绝，中间连续空格与纯短横线是否允许也建议写清。
10. **上限与保留字**：最多 12 包是 `install` 时拒绝还是允许替换同名？当前已定“id 重名拒绝”，则 12 包时 `install` 返回稳定错误且 state 不变；保留字 `dark light cassette crimson sky default` 与 `id` 正则一致按完整小写匹配。
11. **只叠加、无卡绑定**：偏好放在酒馆独立设置而非卡片/会话变量；卡不能读写主题偏好；主题不可声明布局、DOM 选择器、字体、图片、脚本或 URL。经典深浅以外的布局继续挂起，API 不应接受布局字段或预先留出未校验字段。

### 5.2 建议的测试先行门槛

- 严格解析：BOM、空文件、尾随垃圾、重复键（顶层/内层）、`null`、未知字段、大小写变体字段、数组/字符串根、`apiVersion` `1.0`/`1e0`/字符串、非对象 `pack`。
- 逐字段负向：非法 `id`、保留 `id`、`name` 超长/首尾空格/非法字符、`version` 段数或位数错误、颜色短写/长写/缺 `#`/非法十六进制、对比度刚好 4.5 与 4.499 两侧。
- 状态机：初始空 state、`preview` 不写入不改 revision、`install` 不自动激活、重名拒绝、达 12 包拒绝、过时 revision → 409、`select ""` 恢复默认、`remove` 当前包归空、删非当前包保持 active、失败不增 revision、重启持久化、损坏文件回退。
- 响应：三种修改返回完整 state 且 revision 单调加一；错误体不出现输入原文/颜色/名称/文件路径；POST 8192 上下界、包 4096 上下界。

## 6. 可后置的 THEME-2 门槛（不提前开放外部代码）

当前状态：仓库没有第三方主题加载器，宿主主页面不执行任何外部主题 JavaScript；THEME-1 的 JSON 合同不应附带任何脚本入口或“以后再补”的宽松字段。THEME-2 只有在以下门槛全部书面评审并实测通过后，才允许讨论外部交互代码；在此之前保持关闭，且不得以卡脚本的 `trusted` 模式充当替代授权。

1. **隔离**：第三方界面运行在独立的不透明来源沙箱 iframe（不加 `allow-same-origin`），与宿主主页面不同文档；不得注入宿主 DOM/CSS 全局作用域，不得直接 `fetch('/api/...')`，不得访问宿主存储、cookie、变量账本或卡片数据副本；宿主只暴露显式列出的桥接能力，禁止通用 `eval`/命令通道/任意 URL 转发。若需要独立进程/源，必须先给出可验证边界。
2. **授权**：安装前在可信设置入口展示包 id、版本、内容哈希与逐项权限，用户明确确认；授权绑定来源、版本、能力与范围，升级或扩权重新确认；撤销立即生效，包含已排队的定时器、重试和延迟回调；卡片、模型回复、预设或世界书不能安装、启用、授权或修改主题偏好（延续“偏好独立设置、禁止卡绑定”）。不继承卡片脚本的 `trusted` 策略。
3. **消息合同**：只允许版本化、固定 schema 的窄消息；按类型白名单校验字段、大小、频率；核对来源窗口、会话/代次/策略 revision；陈旧帧或跨会话请求丢弃并记固定审计类别；不提供通用事件中继、不默认开放付费模型调用、不在审计/提示中回显不可信文本。沿用“内容不是权限”的最小审计集。
4. **资源**：第三方包自带资源必须自包含、可离线校验，不允许远程 URL、CDN、任意本地路径、外部字体/图片、外链导航或下载；不授予文件系统与网络访问；体积和内存有上限，超限拒绝并保留原状态；渲染失败回退到默认主题而非空白页。
5. **安全重载**：切换/卸载/撤销主题时提升 epoch 或 revision，先撤销能力再销毁旧帧，旧帧的在途响应、定时器、事件监听一律因代次不符被丢弃；新帧安装完成后再原子替换可见状态，失败回滚到上一个可用主题或默认主题；持久化写入原子化、损坏可恢复；任何旧帧不得通过 `window.opener`、存量消息或缓存窗口影响新页面。
6. **验收与发布门槛**：先有合同与失败测试（非法路径/外链、越权 API、伪造来源、跨会话、撤权后回调、超限消息/资源、重载失败回退、重启恢复），再实现；合成场景与独立安全复核通过前不发布外部交互能力。实现前需单独评审，不在 THEME-1 中预留运行入口。

## 7. 结论

- `3df1205`、`6b79ddd`、`e6f548c`、`48050f9` 在合成回归范围内达成其声明目标：受限卡片桥不再触达付费 LLM，命令解析与执行共用一处，撤权/跨局定时路径被阻断，消息/候选快照写入被拒；本轮复测两项均通过。
- 仍待主线决策的已证实缺口：受限模式下无上限的本局整包变量写入与消息/世界书本地副作用、内嵌帧可中止生成或伪造提示、跨帧事件可无约束转发、策略状态缺跨标签页同步、审计仅存内存、EJS 读取作用域与桥不一致。这些不影响本轮合成通过结论，但在对外宣传统一信任边界前应列明或修复。
- THEME-1 合同方向可行，先补齐第 5.1 节的口径并落实测试门槛；THEME-2 继续保持关闭，按第 6 节逐项立门，不把视觉包合同扩展成执行外部代码的入口。
