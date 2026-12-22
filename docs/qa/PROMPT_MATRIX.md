# 提示词兼容矩阵（COMP-3）

本矩阵补齐「世界书激活 / 递归 / 注入顺序 / 宏与正则阶段 / 作用域 / 已执行与未执行请求脚本」的可重跑负对照。只用合成无害咖啡店样本：

- 合成角色卡 `柚栎`（内嵌 `character_book` 与 `regex_scripts`）
- 合成预设 `合成咖啡店矩阵预设`（`SPreset`、`tavern_helper`、`LittleWhiteBox`、预设正则、采样与 stop）
- 隔离 SQLite（`t.TempDir()`）+ 回环上游（`httptest`）或 `pirpc.FakeRuntime`
- 不触碰真实 `data/`、个人 Pi 配置、原卡、凭证或外部模型；样本不含用户路径

运行：

```
CGO_ENABLED=0 go test -count=1 ./internal/worldinfo -run CompatMatrix
CGO_ENABLED=0 go test -count=1 ./internal/macros -run CompatMatrix
CGO_ENABLED=0 go test -count=1 ./internal/card -run CompatMatrix
CGO_ENABLED=0 go test -count=1 ./internal/agent -run PromptMatrix
```

## 1. 世界书（`internal/worldinfo/worldinfo_compat_matrix_test.go`）

| 维度 | 正对照 | 负对照 / 边界 | 观察结果 |
| --- | --- | --- | --- |
| 激活 | constant 前后置、大小写不敏感、正则键 `/咖啡店\|咖啡馆/i`、AND_ANY、NOT_ANY、NOT_ALL、整词命中、角色描述范围 | 大小写敏感、AND_ANY 缺词、AND_ALL 缺词、整词不匹配 `cafeteria`、disabled、trigger 不匹配、默认不扫描 Scenario、Delay=2 首楼 | 与期望集合完全一致；`AllActivated` 按 Order 升序 |
| 递归 | 主触发 → 1 级（含 `delayUntilRecursion:1` 与 `@@@activate`） | `PreventRecursion` 阻断二次、`ExcludeRecursion` 仅第 0 层、`Recursive=false`、`MaxRecursionSteps=1` | 递归边界全部按预期阻断 |
| 注入分区 | `PosBeforeChar` → `StaticBeforeChar`；`PosAfterChar`/`PosEMTop` → `StaticAfterChar`；`PosOutlet` 合并到 `Outlets["HUD"]` | 关键词条目不得进入静态区；装饰器 `@@position depth / @@depth / @@role / @@order / @@activate` 覆盖生效 | 分区、排序、outlet 拼接顺序正确 |
| 时序 | Sticky 在 `scanDepth=1` 下仍保持 1 轮；纯 Cooldown 到期前阻断、到期后复活 | Cooldown 内即使关键词可见也阻断；`ScanDepth=1` 忽略旧楼；`ScanDepth=0` 永不扫描 | 见下方「当前行为观察 1」 |

**当前行为观察 1（已写入测试并显式注释，未改实现）**：同时配置 `sticky=2, cooldown=2` 的条目，在 sticky 结束后的下一回合，其 cooldown 因第 1 回合结束清除 `Protected`、下回合 `chatLen < eff.Start` 被 `cleanExpiredEffects` 清理，导致 sticky 过期后不会再被 cooldown 阻断（测试断言第 3 回合直接复活并重建 `Start=5` 的 cooldown）。单 cooldown 条目工作正常。是否需要按上游语义修正，需主代理决策。

## 2. 宏与正则阶段（`internal/macros/prompt_compat_matrix_test.go`）

| 维度 | 覆盖 | 观察结果 |
| --- | --- | --- |
| 宏作用域/求值 | 注释 `{{// ...}}` 内含 `setvar`/`roll`、`setvar`→`getvar`、嵌套宏（`getvar` 返回值含 `{{char}}`）、`roll:1d1+4`、`reverse`、`outlet`、`{{banned "秘密"}}`、`{{noop}}`、`{{newline}}`/`{{trim}}`、未知宏保留 | 注释内不执行、不泄漏；嵌套宏有界二遍展开；破折宏正常；未知宏原样保留；骰子确定性可复现 |
| 正则 placement / 深度 | `AI_OUTPUT` 限定 `minDepth=1,maxDepth=1` 命中 | depth=0 与 depth=2 不命中 |
| 模式门控 | `MarkdownOnly` 在 markdown 模式命中 | prompt 模式不命中 |
| 旧卡空 placement | 非 prompt/markdown 参数下命中 `USER_INPUT`/`AI_OUTPUT` | 不命中 `WORLD_INFO`；**prompt 模式（`IsPrompt=true`）下不命中**，见观察 2 |
| 作用域隔离 | `WORLD_INFO` 规则命中世界书 | 不泄漏进 `AI_OUTPUT`；反之亦然 |
| 编辑与禁用 | `RunOnEdit=true` 在编辑模式命中 | 默认（`RunOnEdit=false`）编辑模式不命中；`Disabled` 永不执行 |
| 规则链顺序 | `a→b→c` 依次串联 | 反序 `c,a` 只得到 `b`，证明顺序敏感 |
| `substitute_find_regex` | RAW 将 `{{user}}="A.B"` 当模式匹配 `AxB` 与 `A.B` | ESCAPED 仅匹配字面 `A.B` |

**当前行为观察 2（已写入测试，未改实现）**：`PromptOnly=false && MarkdownOnly=false` 的旧卡空 placement 脚本只在既非 prompt 也非 markdown 的参数下生效；`cleanTurnForPrompt` 传 `IsPrompt=true`，因此旧卡里未显式设置 `promptOnly`/`placement` 的正则不会进入提示词清洗。是否属上游语义偏差待复核。

## 3. 预设脚本解析：已执行 vs 未执行（`internal/card/preset_compat_matrix_test.go`）

| 脚本/扩展 | 合成样本 | 解析结果 | 兼容报告/泄漏断言 |
| --- | --- | --- | --- |
| `SPreset.FinalRequestProcessing` | enabled=true | 提取脚本正文供 goja 执行 | 报告标明已由后端 goja 执行 |
| `SPreset.OutputPreprocessing` | enabled=true，含 `toolCallFormatter`/`consumeToolCalls` | 提取脚本与两个标志 | — |
| `SPreset.ChatSquash` | enabled=true，`stop_string="</SQUASH>"` | 提取结构 | — |
| `SPreset.ToolBindings` | `menu_binding` enabled=true，`disabled_binding` enabled=false | 仅编译提取 `menu_lookup` 与描述 | 禁用绑定代码/标记不进入 ParsedPreset |
| `SPreset.MessageInjections` | `inj1` enabled=true，`inj_disabled` enabled=false | 仅提取 `inj_call_1` 工具调用/结果 | 禁用注入不进入 ParsedPreset |
| `tavern_helper.scripts` | 1 启用 + 1 禁用 | 仅提取启用脚本 | 报告：已启用数量 + 「浏览器事件钩子，后端不执行」；禁用脚本名/标记不出现 |
| `LittleWhiteBox` | 启用且脚本体 >300 字符 | 不提取脚本体、后端不执行 | 报告给出小白X提示与「后端不执行」；解析产物不含脚本正文/标记 |
| 采样映射 | `stop:["</END>"]` | `Sampling.Stop` 保留 | — |

负对照（`TestPresetCompatMatrixNegativeControlsNoFalseWarnings`）：全部脚本/绑定/注入 disabled、小白X脚本体过短时，不提取任何脚本、不产生任何「后端执行/不执行」报告条目。**观察 3**：`HasRequestScript` 为原始 JSON 字符串包含判断，即使 `FinalRequestProcessing.enabled=false` 仍为 true（徽标层），但提取与兼容报告正确保持为空/无警告；测试只记录不断言该徽标。

## 4. 最终请求矩阵：直连 vs Pi RPC 边界（`internal/agent/prompt_compat_matrix_test.go`）

同一样本、同一会话分别走直连（`httptest` 上游）与 `pirpc.FakeRuntime`，逐字段断言最终请求。

| 阶段 | 直连最终 payload | Pi `TurnRequest` | 说明 |
| --- | --- | --- | --- |
| 字节稳定系统前缀 | `messages[0]`：卡片描述（含 outlet 展开）、Scenario、`StylePrompt`（预设 pre 条目+宏/骰子展开）、`<worldbook_constant_before>`/`<worldbook_constant>`、author_note | `SystemPrompt` 同一前缀 + `<available_preset_tools>` 目录（`menu_lookup`/`preset_tool`） | 系统前缀均不含 `{{`、动态词条、depth、禁用词条 |
| 预设消息注入 | `messages[1..2]`：assistant `tool_calls`（`inj_call_1`/`menu_lookup`）+ `tool` 结果 `美式 18 元` | `HistoryMessages[0..1]` 同结构 | 工具调用与结果 ID 成对 |
| 历史清洗（正则阶段） | `messages[3]`：`欢迎光临，今天想喝点什么？（已清洗）` | 同 | 卡片+预设 `PromptOnly`、`minDepth=1,maxDepth=1` 生效；`MarkdownOnly` 不生效；草稿被删 |
| 世界书递归正则 | `messages[5]` 动态尾巴：`拿铁使用来自家乡的烘焙咖啡豆。`、`旅人的家乡在雾港。` | `TailContext` 同内容（Pi 桥追加到用户消息末尾，见约束 #5082） | 递归 +1、`WORLD_INFO` 正则生效；静态常量/禁用词条不重复进入尾巴 |
| 世界书 depth 注入 | `messages[4]`（user 角色）：`### 吧台提示\n吧台提示：今日推荐拿铁。` | `HistoryMessages[3]`（role=user） | 位于动态尾巴和最新用户消息之前 |
| 最新用户消息 | `messages[6]`：`我想喝拿铁，少糖[FRP]` | `UserMessage` 同 | 先用户正则「半糖→少糖」，再 FRP 改写 |
| 工具定义 | `tools` 含 `menu_lookup` 与内置 `update_vars` | `HasPresetTools=true` + 系统目录 | 禁用绑定/未执行脚本不出现 |
| 采样与 stop | `temperature=0.65`（覆盖设置 0.85）、`top_p=0.9`、`stop=["</END>","<CAFE_STOP>"]` | `FakeRuntime` 捕获的 `TurnRequest` 无采样/stop 字段可断言 | 直连由预设采样 + TavernHelper `CHAT_COMPLETION_SETTINGS_READY` 钩子追加 `<CAFE_STOP>` |
| 执行边界（trace） | 有 `preset_tavern_helper`（1 个脚本）+ `preset_request_script`（已更新本次请求） | 有 `preset_request_script`，**无** `preset_tavern_helper` | **观察 4**：TavernHelper 设置就绪钩子只在直连路径执行；Pi 路径不执行该钩子，也无对应 stop 注入 |
| 未执行脚本 | `LWB_RAN`/`LWB_EXECUTED`/`DISABLED_TH` 不进入 payload 或 trace | 同 | 小白X与禁用脚本在两条路径都不执行 |

### 观察 4 的边界说明

- `FinalRequestProcessing` 在两条路径都执行（在运行时分支之前改写 `msgs`），故 Pi 路径也能看到 `少糖[FRP]`。
- `tavern_helper` 的 `CHAT_COMPLETION_SETTINGS_READY` 钩子只在直连分支运行并改写 stop；Pi 分支不运行，现有 `pirpc.TurnRequest` 也不携带 stop 列表。测试断言「Pi 路径不产生 `preset_tavern_helper` trace」，不把停止词结论推广到 Pi。
- 本轮只用 `FakeRuntime` 验证宿主冻结的 `TurnRequest` 边界；随包 Pi 进程的最终 HTTP payload 由现有 `preset_payload_bundled_test.go` 等覆盖。

## 5. 未纳入本矩阵（保留在既有测试/回归）

- `OutputPreprocessing` 启用态执行、`ChatSquash` 启用态合并、`toolCallFormatter`/`consumeToolCalls` 运行期语义。
- 真实随包 Pi 进程与真实上游的最终 HTTP payload（工具定义、停止词、采样）。
- EJS `injectPrompt`、变量/MVU 回合事务、浏览器渲染层与 `regex_scripts` 显示侧。

## 6. 本轮结论

- 四个新测试文件在隔离环境下通过；未修改任何业务代码、既有测试或路线图。
- 观察 1（sticky+cooldown 组合被提前清理）、观察 2（旧卡空 placement 在 prompt 清洗不生效）、观察 3（`HasRequestScript` 徽标不看 enabled）、观察 4（TavernHelper 设置钩子仅直连）均以测试/断言固定当前行为，未擅自修正，待主代理决定是否立项。
