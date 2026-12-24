# Pi-Tavern HTTP API 参考（DVT-1）

> 机器可读清单：[`http-api.json`](http-api.json)。本文件与清单均由 `scripts/check_http_api.py` 对照 `internal/webui/server.go` 自动校验：漏项、重复、非法方法/路径、缺少响应或 SSE 终态说明、Markdown 漏记路由都会非零退出。

## 全局约定

- `tool_trace` 与楼层历史里的工具追踪仅显示分类和安全提示；不透传原始参数、结果或扩展工具自定义名称。正常剧情、变量和玩家存档不是诊断数据，分享前仍应自行检查。

- 启动入口：`cmd/pi-tavern --web 127.0.0.1:4329 --data-dir <隔离目录>`，示例地址 `http://127.0.0.1:4329`（不传 --web 则为桌面模式）。
- 隔离与鉴权：全部持久化数据写入 --data-dir；角色卡源目录按只读处理；本地/局域网信任模型，无鉴权；不要暴露到不可信网络。
- 错误形状：除阅读偏好接口使用 text/plain、头像/NotFound 使用 text/plain 外，错误体为 {"error":"..."}。
- 跨源保护：所有 /api/* 请求 中，浏览器 Origin 非空且不等于当前 scheme://Host，或 Sec-Fetch-Site 为 cross-site/same-site 时拒绝，返回 HTTP 403 `{"error":"cross-origin browser API access denied"}`。
- 静态路由：GET /（含 /vendor/* 静态资源）由嵌入前端提供，不属于业务 API；/vendor/* 响应带 Access-Control-Allow-Origin: *。
- 读写标记：mutating=true 表示调用会修改服务端持久化或会话状态（包括 GET /api/sessions/detail 的变量自动回填）；false 表示只读查询、探测或纯外部生成调用。
- 桌面操作者凭证：`POST /api/sessions/message-state` 与 `POST /api/sessions/catchup` 仅桌面顶层可信窗口可用，请求须预载每进程凭证头 `X-PT-Operator`；该凭证不可从任何接口获取，Web/LAN 模式一律禁用。`POST /api/chat/stream` 仅当桌面可信输入框经同一预载通道携带可选 `catchupScope` 时附带相同凭证；缺省关闭追赶，旧 API 不变。`GET /api/cards/detail` 的可选 `scriptSourceVersion` 仅作版本标识，不是授权凭证。
- 带 `?` 的 query 参数不出现在路由路径中；路径均为 `server.go` 实际注册的 `METHOD /path` 模式。

## 路由总表

### 健康与卡片

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/health` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`ok`, `engine`, `nativeDialog` | 无显式业务错误 | 无持久化副作用 |
| `GET /api/cards` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`cards` | 500 `<err.Error()>`：读取 SQLite 卡片索引失败 | 无持久化副作用 |
| `GET /api/cards/dirs` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`dirs`, `detected`, `managedDir`, `nativeDialog` | 500 `<err.Error()>`：读取 watched_dirs 失败 | 只读探测本机常见 SillyTavern 目录是否存在（不写入数据库） |
| `DELETE /api/cards/dirs` | 写 | `dir`（query, string, 必填）：要取消挂载的目录绝对路径 | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `missing dir`：缺少或空白 dir 参数<br>500 `<err.Error()>`：删除 watched_dirs 记录失败 | 从 SQLite watched_dirs 删除记录；不修改该目录内的卡片文件 |
| `POST /api/cards/pick-dir` | 写 | 无 | 200 `application/json; charset=utf-8`；字段：`fallback | canceled | dir, stats, indexed` | 500 `<err.Error()>`：原生对话框失败或扫描/入库失败 | 桌面模式弹出系统目录选择器；无原生对话框时返回 fallback，由浏览器 webkitdirectory 接管；选中目录后扫描角色卡、写入卡片索引并记录 watched_dirs；响应三种形态：{"fallback":"webkitdirectory"}、{"canceled":true} 或 {"dir":...,"stats":...,"indexed":...}。 |
| `POST /api/cards/pick-files` | 写 | 无 | 200 `application/json; charset=utf-8`；字段：`fallback | canceled | imported, count` | 500 `<err.Error()>`：原生对话框失败或导入失败 | 桌面模式弹出系统文件选择器；无原生对话框时返回 fallback=files；把选中的 .png/.json/.charx 复制到 <data-dir>/cards/ 并写入卡片索引；无对话框时返回 {"fallback":"files"}；取消返回 {"canceled":true}。 |
| `POST /api/cards/upload` | 写 | `files`（multipart, file[], 必填）：表单字段 files，可多个；仅接收 .png/.json/.charx | 200 `application/json; charset=utf-8`；字段：`imported`, `count` | 400 `<multipart 解析错误>`：请求不是合法 multipart/form-data 或超过 64 MiB<br>500 `managed cards dir unavailable`：未配置托管卡目录<br>500 `<err.Error()>`：写卡片索引失败 | 把有效文件写入 <data-dir>/cards/（同名自动加随机后缀），解析成功才入库索引；无效文件从托管目录删除 |
| `POST /api/cards/scan` | 写 | `dir`（body, string, 必填）：要扫描的目录路径 | 200 `application/json; charset=utf-8`；字段：`stats`, `indexed` | 400 `missing dir`：请求 JSON 非法或 dir 为空<br>500 `<err.Error()>`：目录扫描或索引写入失败 | 递归扫描目录、Upsert 卡片摘要并把目录记录进 watched_dirs |
| `GET /api/cards/avatar` | 读/探针 | `id`（query, string, 必填）：卡片 ID | 200 `image/png` | 404 `404 page not found`：缺少 id、卡片不存在或文件不是 .png（text/plain） | 无持久化副作用；成功响应带 Cache-Control: public, max-age=86400；失败走 http.NotFound，非 JSON。 |
| `GET /api/cards/detail` | 读/探针 | `id`（query, string, 必填）：卡片 ID；`__scratch__` 返回内置灵感卡占位 | 200 `application/json; charset=utf-8`；字段：`card`, `greetings`, `worldbookEntries`, `hasAvatar`, `scriptSourceVersion`, `isScratch` | 400 `missing id`：缺少 id 参数<br>404 `card not found`：GetCardPath 找不到卡片<br>500 `<err.Error()>`：解析卡片文件失败 | 无持久化副作用；响应中 card.loreEntries[].content 被清空，完整词条在 worldbookEntries 中返回。 |

### Pi 与设置

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `POST /api/pi/extension-ui-response` | 写 | `id`（body, string, 必填）：extension_ui 事件里的请求 id<br>`sessionId`（body, string, 必填）：发起请求的会话 id<br>`confirmed`（body, boolean, 可选）：confirm 对话框结果<br>`value`（body, string, 可选）：select/input/editor 的返回值<br>`cancelled`（body, boolean, 可选）：true 表示取消任何待决对话框 | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `missing id or sessionId`：请求体非法、缺少 id 或 sessionId、超过 1 MiB<br>409 `dialog no longer pending`：对话框不存在、已超时或已回应 | 唤醒等待中的 Pi 扩展 UI 请求通道；不写入业务表 |
| `GET /api/pi/status` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`pi`, `effectiveRuntimeMode` | 无显式业务错误 | 按当前设置刷新内存中的 Pi 运行时来源策略；piClient 可用时探测 Pi 状态；即使 piClient 未初始化也返回 200，pi.available=false。 |
| `GET /api/pi/models` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`piModels`, `models`, `activeModel`, `pi`, `piModelsConfig` | 502 `本机 Pi RPC 未初始化`：piCli 为 nil<br>502 `<err.Error()>`：Pi RPC 模式下 ListModels 失败 | Pi RPC 模式会向本地 Pi 进程发起模型列表请求；direct 模式不请求上游、不写入设置；piModelsConfig 取值 missing/managed/manual，只读检查 <data-dir>/pi/models.json。 |
| `GET /api/settings/reading` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`width`, `fontSize`, `lineHeight`, `paragraphGap`, `panelWidth` | 500 `reading settings unavailable`：读取 app_settings 失败（text/plain） | 无持久化副作用 |
| `POST /api/settings/reading` | 写 | `width`（body, integer, 可选）：正文宽度百分比，0 表示自动，或 40..100<br>`fontSize`（body, integer, 必填）：12..28<br>`lineHeight`（body, number, 必填）：1.2..2.4<br>`paragraphGap`（body, integer, 必填）：0..40<br>`panelWidth`（body, integer, 必填）：40..100 | 200 `application/json; charset=utf-8`；字段：`width`, `fontSize`, `lineHeight`, `paragraphGap`, `panelWidth` | 400 `invalid reading settings`：请求体超过 1024 字节、JSON 非法或字段越界（text/plain）<br>500 `reading settings unavailable`：保存 app_settings 失败（text/plain） | 写入 SQLite app_settings 的 reading 键（跨卡共享） |
| `GET /api/settings/palettes` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`revision`, `active`, `packs` | 500 `palette settings unavailable`：读取 app_settings 失败 | 无持久化副作用；默认返回 `{"revision":0,"active":"","packs":[]}`；坏值回退默认状态；偏好独立存于 app_settings 的 `palettes` 键，不绑定角色卡。 |
| `POST /api/settings/palettes` | 写 | `action`（body, string, 必填）：preview、install、select 或 remove<br>`revision`（body, integer, 可选）：install/select/remove 必填，当前状态版本号<br>`pack`（body, object, 可选）：preview/install 必填，THEME-1 v1 严格 JSON 包（最大 4096 字节）<br>`id`（body, string, 可选）：select/remove 必填，select 传空串恢复默认 | 200 `application/json; charset=utf-8`；preview 字段：`pack`；install/select/remove 字段：`revision`, `active`, `packs` | 400 `invalid palette request`：外层 JSON 非严格、请求超过 8192 字节或缺少必需字段<br>400 `invalid palette`：配色包结构/字符集/对比度（深色对 `#1f1c19`、浅色对 `#faf7f0` 各 >=4.5）不合规<br>400 `palette limit reached`：已安装 12 个包<br>404 `palette not found`：指定 id 不存在<br>409 `palette revision conflict`：revision 过时<br>409 `palette id already exists`：id 重名<br>500 `palette settings unavailable`：读写 app_settings 失败 | preview 不写入；install 不自动激活；select/remove 原子写入 app_settings 的 `palettes` 键并自增 revision；remove 当前激活包恢复默认配色；错误不回显请求原文。 |
| `GET /api/settings` | 读/探针 | `startup`（query, string, 可选）：=1 时跳过 Pi 状态探测，仅用于启动恢复 | 200 `application/json; charset=utf-8`；字段：`settings`, `effectiveRuntimeMode`, `pi`, `piModelsConfig` | 500 `<err.Error()>`：读取设置失败 | 按设置刷新内存运行时策略；未带 startup=1 且 piCli 可用时探测 Pi 状态；返回的 settings 不含明文 apiKey，只含 hasApiKey，并含 `contextWindow`、`contextRetry`。 |
| `POST /api/settings` | 写 | `<body>`（body, object, 必填）：store.AppSettings JSON：runtimeMode, runtimeSource, providerType, baseUrl, apiKey, defaultModel, models, modelsSource, userName, userPersona, stylePrompt, activePresetName, thinkingLevel, enableZhuyinCodec, cardScriptPolicy, temperature, constantLoreMaxChars, magicContextEnabled, hotWindowTurns, rollupChunkTurns, cacheTtlSeconds, summaryModel, contextWindow, contextRetry 等<br>`contextWindow`（body, integer, 可选）：上下文窗口 token 数，0 表示未知，或 1024..10000000；越界/非法值归一为 0<br>`contextRetry`（body, boolean, 可选）：是否显式允许一次可能付费的明确超窗重试，默认 false | 200 `application/json; charset=utf-8`；字段：`settings`, `effectiveRuntimeMode`, `pi`, `piModelsConfig`, `piModelsUpdated`, `piModelsNotice` | 400 `invalid payload`：请求 JSON 非法<br>500 `<err.Error()>`：保存设置失败<br>500 `写入隔离 Pi 配置失败: <err>`：Pi RPC 模式下同步托管 models.json 失败 | 保存到 SQLite app_settings；刷新内存运行时策略；当 effectiveRuntimeMode=pi_rpc 时同步 <data-dir>/pi/models.json（手工维护的文件不覆盖，返回 notice）；piCli 可用时探测 Pi 状态；defaultModel、baseUrl、providerType、modelsSource、runtimeMode 或 runtimeSource 实际变化时清除 contextWindow 与 contextRetry（同一次请求携带也清除，需在新范围再次显式保存） |
| `POST /api/settings/models` | 读/探针 | `baseUrl`（body, string, 可选）：上游地址；留空时用已保存地址<br>`apiKey`（body, string, 可选）：上游密钥；留空仅在地址与协议匹配已存凭证时复用<br>`providerType`（body, string, 可选）：openai 或 gemini<br>`defaultModel`（body, string, 可选）：可选默认模型，用于探测上下文<br>`models`（body, string[], 可选）：可选模型名列表 | 200 `application/json; charset=utf-8`；字段：`models` | 400 `请先填写上游地址`：未提供 baseUrl 且历史设置也无地址<br>502 `<err.Error()>`：向上游拉取模型失败 | 向指定上游发起模型列表 HTTP 请求；不修改设置、不读取 Pi 缓存列表；凭证复用严格限定同一 baseUrl 且同一 providerType；地址或协议变化时不复用旧 key。 |

### 对话

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `POST /api/chat/stream` | 写 | `sessionId`（body, string, 必填）：目标会话 id<br>`content`（body, string, 可选）：用户消息正文；regenerate=true 时可空<br>`model`（body, string, 可选）：覆盖本次模型名<br>`regenerate`（body, boolean, 可选）：true 为重生成最后一楼，不追加 user 楼<br>`thinkingLevel`（body, string, 可选）：思考强度枚举；非法值返回 400；省略用设置值<br>`catchupScope`（body, string, 可选）：桌面可信输入框经同一预载通道从 `POST /api/sessions/catchup` 获得的 scope；缺省关闭追赶，旧 API 不变<br>`X-PT-Operator`（header, string, 可选）：仅携带 catchupScope 时必填的桌面可信输入框预载每进程操作者凭证；不可从接口获取，Web/LAN 禁用<br>`images`（body, array, 可选）：图片数组；解析为 MediaAttachment 存入 user 楼 stateJson<br>`images[].dataUrl`（body, string, 可选）：data:image/...;base64,... 形式的数据 URL<br>`images[].data`（body, string, 可选）：base64 数据或完整 data URL；省略 mimeType 默认 image/png<br>`images[].mimeType`（body, string, 可选）：图片 MIME，配合 data 使用<br>`images[].name`（body, string, 可选）：附件文件名 | 200 `text/event-stream; charset=utf-8` | 400 `missing sessionId`：JSON 非法或 sessionId 为空<br>400 `未知的思考强度`：thinkingLevel 非合法枚举值<br>400 `<ParseDataURL 错误>`：images 无法解析为合法 data URL<br>500 `<err.Error()>`：AppendTurn 追加 user 楼失败<br>500 `streaming unsupported`：ResponseWriter 不支持 Flusher | 若不 regenerate 且有正文或图片，先向会话追加 user 楼并发送 user_turn 事件；调用直连上游或 Pi RPC 完成生成；按模式可能触发 card_lore/update_vars/memory_store 等工具；成功时原子提交 assistant 楼、变量/世界书快照、记忆、变量账本事件与审计；可能触发章节合并和 chapter_rollup 事件；失败/取消/协议不完整时回滚回合事务，不落库半截回复；流式事件字段：type, delta, toolName, toolTitle, toolDetail, varsJson, chapter, turn, promptTokens, cachedTokens, cacheRatio, error, extensionUI。客户端断开会取消 context 并中止当前回合。可选 catchupScope 仅在桌面可信输入框通过同一预载通道携带相同 X-PT-Operator 时生效，按本窗口有效授权与限额执行追赶；未携带时关闭追赶且旧 API 行为不变。 |

### 会话

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/sessions` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`sessions` | 500 `<err.Error()>`：读取 sessions 失败 | 无持久化副作用 |
| `POST /api/sessions` | 写 | `cardId`（body, string, 可选）：卡片 id；留空时创建灵感/随手聊局（内部 `__scratch__`）<br>`title`（body, string, 可选）：自定义标题；空时按无痕/正式及 greetingIndex 自动生成<br>`greetingIndex`（body, integer, 可选）：选择开场白下标，越界回退 0<br>`ephemeral`（body, boolean, 可选）：是否无痕局；`__scratch__` 卡缺省为 true，普通角色卡缺省为 false<br>`scratchPrompt`（body, string, 可选）：灵感/随手聊局的系统提示词 | 200 `application/json; charset=utf-8`；字段：`session`, `turns` | 400 `invalid payload`：请求 JSON 非法<br>404 `card not found`：普通角色卡路径不存在<br>500 `<err.Error()>`：解析卡片或创建会话失败 | 创建会话记录；普通角色卡读取初变量与问候语并做宏替换，写入开场白楼层；无痕局只存在内存表，不写正式 sessions/turns 表 |
| `POST /api/sessions/promote` | 写 | `sessionId`（body, string, 必填）：要转正的会话 id<br>`title`（body, string, 可选）：转正后的标题；空时自动推导 | 200 `application/json; charset=utf-8`；字段：`session`, `turns` | 400 `missing sessionId`：请求体非法或缺少 sessionId<br>500 `<err.Error()>`：转正事务失败 | 在事务内把无痕快照写入正式 sessions/turns/chapters 等表并返回新 id；若本就是正式局则原样返回；非无痕局调用无副作用，直接返回原会话与楼层。 |
| `POST /api/sessions/reset` | 写 | `sessionId`（body, string, 必填）：无痕会话 id<br>`greetingIndex`（body, integer, 可选）：要重置到的开场白下标 | 200 `application/json; charset=utf-8`；字段：`session`, `turns` | 400 `missing sessionId`：请求体非法或缺少 sessionId<br>400 `only ephemeral sessions support reset`：目标不是无痕局<br>404 `session not found`：会话不存在<br>500 `<err.Error()>`：重置失败 | 仅重置无痕会话的楼层、变量和世界书状态到初始值；正式局拒绝 |
| `POST /api/sessions/scratch-prompt` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`scratchPrompt`（body, string, 可选）：新的系统提示词<br>`title`（body, string, 可选）：新标题 | 200 `application/json; charset=utf-8`；字段：`session` | 400 `missing sessionId`：请求体非法或缺少 sessionId<br>500 `<err.Error()>`：更新失败 | 更新会话 scratch_prompt 与可选标题 |
| `POST /api/sessions/lore-overrides` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`loreOverridesJson`（body, string, 可选）：覆写规则 JSON 字符串 | 200 `application/json; charset=utf-8`；字段：`status`, `session` | 400 `missing sessionId`：请求体非法或缺少 sessionId<br>500 `<err.Error()>`：更新失败 | 更新会话 lore_overrides_json 字段 |
| `GET /api/sessions/detail` | 写 | `id`（query, string, 必填）：会话 id | 200 `application/json; charset=utf-8`；字段：`session`, `turns`, `chapters`, `externalWorldbooks`, `externalEntries`, `effectivePersona` | 400 `missing id`：缺少 id 参数<br>404 `session not found`：会话不存在<br>500 `<err.Error()>`：读取楼层失败 | 读取为主，但若 varsJson 为空或 "{}" 且角色卡含 [InitVar]，会自动回填并持久化会话 vars_json（写操作）；无痕局同样可读；不产生其他业务写入；因存在自动回填写副作用，标为 mutating=true；常规场景可视为只读详情查询。 |
| `GET /api/sessions/chapters` | 读/探针 | `id`（query, string, 必填）：会话 id | 200 `application/json; charset=utf-8`；字段：`chapters`, `totalTurns`, `coldCutIdx`, `hotTurns`, `magicConfig` | 400 `missing id`：缺少 id 参数<br>500 `<err.Error()>`：读取章节失败 | 只读查询章节、楼层数与设置中的 magicContext 配置 |
| `POST /api/sessions/chapters/rollup` | 写 | `sessionId`（body, string, 必填）：会话 id | 200 `application/json; charset=utf-8`；字段：`chapter`, `chapters` | 400 `missing sessionId`：缺少 sessionId<br>400 `<err.Error()>`：合并失败（未配置模型、楼层不足或模型调用失败） | 调用模型总结冷楼层并写入章节记录；可能更新章节状态与相关记忆/上下文数据 |
| `POST /api/sessions/chapters/update` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`chapterId`（body, integer, 必填）：章节 id，>0<br>`title`（body, string, 可选）：标题<br>`summary`（body, string, 可选）：摘要<br>`stateNote`（body, string, 可选）：状态备注<br>`hooks`（body, string, 可选）：伏笔/钩子<br>`pinned`（body, boolean, 可选）：是否固定 | 200 `application/json; charset=utf-8`；字段：`chapter`, `chapters` | 400 `invalid payload`：JSON 非法、缺少 sessionId 或 chapterId<=0<br>500 `<err.Error()>`：更新章节失败 | 更新会话章节记录并返回最新章节列表 |
| `POST /api/sessions/chapters/delete` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`chapterId`（body, integer, 必填）：章节 id，>0 | 200 `application/json; charset=utf-8`；字段：`status`, `chapters` | 400 `invalid payload`：JSON 非法、缺少 sessionId 或 chapterId<=0<br>500 `<err.Error()>`：删除章节失败 | 删除章节记录并返回最新章节列表 |
| `POST /api/sessions/chapters/flashback` | 读/探针 | `sessionId`（body, string, 必填）：会话 id<br>`query`（body, string, 可选）：检索关键词/查询 | 200 `application/json; charset=utf-8`；字段：`hits`, `coldCutIdx` | 400 `missing sessionId`：JSON 非法或缺少 sessionId<br>500 `<err.Error()>`：读取楼层失败 | 只读检索；coldCutIdx<=0 时退化为在全部楼层检索，最多返回 3 条命中 |
| `POST /api/sessions/turn` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`role`（body, string, 可选）：角色，缺省 user<br>`content`（body, string, 必填）：楼层正文，不能空白<br>`stateJson`（body, string, 可选）：该楼层 stateJson 原文 | 200 `application/json; charset=utf-8`；字段：`turn` | 400 `invalid payload`：JSON 非法、sessionId 为空或 content 空白<br>500 `<err.Error()>`：追加楼层失败 | 向会话追加楼层并推进会话 updated_at 与 state_revision（使在途回合事务冲突） |
| `POST /api/sessions/vars` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`varsJson`（body, string, 可选）：新的完整变量 JSON 字符串<br>`source`（body, string, 可选）：事件来源，缺省 manual | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `invalid payload`：JSON 非法或缺少 sessionId<br>500 `<err.Error()>`：更新变量失败 | 更新会话 vars_json；若会话此前存在非空变量快照，追加一条 VariableEvent（before/after/source）；不对 varsJson 做 JSON 语法校验 |
| `GET /api/sessions/vars/events` | 读/探针 | `runId`（query, string, 可选）：仅查本局对应已提交事件，忽略 limit；events 只含 id、turnId、changes（path、before/after 为 JSON 文本，缺值省略）。未匹配返回空数组。<br> `sessionId`（query, string, 必填）：会话 id<br>`limit`（query, integer, 可选）：返回条数，1..200，缺省 50；非法值静默回退默认 | 200 `application/json; charset=utf-8`；字段：`events` | 400 `missing sessionId`：缺少 sessionId<br>500 `<err.Error()>`：读取账本失败 | 只读查询，支持无痕局内存账本 |
| `GET /api/turn/transactions` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`limit`（query, integer, 可选）：返回条数，1..200，缺省 50；非法值回退默认<br>`runId`（query, string, 可选）：本局运行号，指定后忽略 limit<br>`after`（query, integer, 可选）：须有 runId，非负活动游标，默认 0 | 200 `application/json; charset=utf-8`；字段：`transactions` | 400 `missing sessionId`：缺少 sessionId<br>400 `invalid run cursor`：运行或游标无效<br>500 `turn diagnostics unavailable`：读取事务失败 | 只读查询，限本局事务标识、状态、版本和时间；不含恢复快照、工具清单或原因原文 |
| `GET /api/turn/audit` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`limit`（query, integer, 可选）：返回条数，1..500，缺省 100；非法值回退默认 | 200 `application/json; charset=utf-8`；字段：`audit` | 400 `missing sessionId`：缺少 sessionId<br>500 `turn diagnostics unavailable`：读取审计失败 | 只读查询；含无痕局内存审计；调用号为不透明引用，工具名与详情仅保留分类 |
| `POST /api/sessions/vars/rollback` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`eventId`（body, integer, 必填）：账本事件 id，>0<br>`useAfter`（body, boolean, 可选）：false 取事件 beforeJson，true 取 afterJson | 200 `application/json; charset=utf-8`；字段：`ok`, `event`, `varsJson`, `session` | 400 `missing sessionId or eventId`：JSON 非法、缺少 sessionId 或 eventId<=0<br>400 `<err.Error()>`：事件不存在、快照非合法 JSON 对象或更新失败 | 把会话 vars_json 设为目标快照，并追加一条 source=ledger_rollback 的新变量事件（回滚本身也记账） |
| `POST /api/sessions/catchup` | 写 | `X-PT-Operator`（header, string, 必填）：桌面顶层可信窗口预载的每进程操作者凭证（不可从接口获取，Web/LAN 禁用）<br>`action`（body, string, 必填）：status、grant 或 revoke；status 返回当前窗口授权状态与可用额度<br>`sessionId`（body, string, 必填）：目标会话 id；仅启用整理、已知上下文窗口、存在默认模型且摘要模型为空或与默认模型相同、且为正式非 scratch 局可授权（限直连或随包 Pi，外部 Pi 不可授权）<br>`scope`（body, string, 可选）：grant 必须携带 status 返回的 scope；revoke 必须携带 scope；scope 仅本窗口进程内有效，重启不自动续，切换配置即撤权<br>`calls`（body, integer, 可选）：grant 必填，追赶最大调用数，1..64<br>`batchInput`（body, integer, 可选）：grant 必填，单批最大输入量，256..100000<br>`batchOutput`（body, integer, 可选）：grant 必填，单批最大输出量，128..2048<br>`totalInput`（body, integer, 可选）：grant 必填，授权期内累计最大输入量，256..2000000<br>`wallSeconds`（body, integer, 可选）：grant 必填，追赶等待墙钟上限（秒），5..600<br>`minutes`（body, integer, 可选）：grant 必填，授权有效分钟数，1..1440<br>`tier2`（body, boolean, 可选）：grant 必填，是否允许二级合并摘要 | 200 `application/json; charset=utf-8`；字段：`ok`, `scope`, `model`, `protocol`, `window`, `active`, `pending`, `remainingCalls`, `remainingInput`, `expiresAt` | 400 `invalid_shape`：请求 JSON 非法、action 未知、必填字段缺失或类型非法，或限额越界（calls 1..64、batchInput 256..100000、batchOutput 128..2048、totalInput 256..2000000、wallSeconds 5..600、minutes 1..1440）<br>403 `denied`：缺少/无效 X-PT-Operator、非桌面顶层可信窗口或 Web/LAN 请求<br>409 `unavailable`：scope 未知或与当前会话/配置冲突，或当前不可授予（未启用整理、窗口未知、无默认模型、摘要模型非空且不同于默认模型、非正式或 scratch 局）及服务不可用 | 仅桌面顶层可信窗口预载 X-PT-Operator 时可用；status 返回当前窗口授权状态，grant 按 status 所获 scope 及全部限额授予/替换本窗口授权，revoke 撤销当前 scope；授权仅在本窗口进程内有效，重启不自动续，切换配置即撤权，已发生的调用扣费保留，不因撤权退回；不写入会话楼层、vars_json 或设置，追赶调用仍按限额逐批占额并复核失效，不自动重发失败或结果未知的批次。响应字段：ok、scope、model、protocol、window、active、remainingCalls、remainingInput、expiresAt；scope 为窗口内不透明引用，不含密钥；仅桌面可信输入框通过同一 X-PT-Operator 预载通道请求 `POST /api/chat/stream` 时可附带可选 catchupScope 字符串，缺省关闭且旧 API 不变。 |
| `POST /api/sessions/message-state` | 写 | `X-PT-Operator`（header, string, 必填）：桌面顶层可信窗口预载的每进程操作者凭证（不可从接口获取，Web/LAN 禁用）<br>`action`（body, string, 必填）：grant、bind、write 或 revoke<br>`sessionId`（body, string, 可选）：grant/bind 必填，目标会话 id<br>`sourceVersion`（body, string, 可选）：grant/bind/write 必填，卡片脚本来源版本（仅版本标识，非授权）<br>`turnId`（body, integer, 可选）：grant/bind 必填，宿主选中的非系统末页楼层 id<br>`grantId`（body, string, 可选）：bind/revoke 必填，grant 返回的授权引用<br>`frameHandle`（body, string, 可选）：write 必填，bind 返回的短期帧句柄<br>`write`（body, object, 可选）：write 必填，store.MessageWrite 请求体 | 200 `application/json; charset=utf-8`；grant 字段：`ok`, `grantId`, `expiresAt`, `page`；bind 字段：`ok`, `frameHandle`, `page`, `views`（本局非系统楼的独立消息页，只含 turnId、slot、revision、value；最多 8192 页、原始值合计 4 MiB，超限整体拒绝）；write 字段：`ok`, `receipt`；revoke 字段：`ok` | 400 `invalid_shape`：action/必填字段缺失、类型非法、未知 action 或 write 不符合 store.MessageWrite<br>403 `denied`：缺少/无效 X-PT-Operator、非桌面顶层可信窗口、Web/LAN 请求，或授权/帧/来源失效、跨局<br>409 `stale_target`：目标页非当前选中非系统末页或帧/页代次失配<br>409 `revision_conflict`：baseRevision 与当前页版本冲突<br>409 `operation_conflict`：同 sessionId+operationId 绑定不同动作/目标/参数<br>409 `needs_fork`：目标为有后续剧情的历史楼<br>409 `init_required`：旧档无行，普通补丁前需显式 initialize<br>500 `unavailable`：无法生成不透明句柄或存储写入不可用 | 仅桌面顶层可信窗口携带 X-PT-Operator 且内嵌卡脚本宿主选中非系统末页时可用；grant 替换旧授权并作废旧帧，bind 派生短期帧并退休上一帧，write 按 store.MessageWrite 契约写独立消息状态并返回回执，revoke 仅撤销当前授权；不修改整局 vars_json、pre/post 快照或世界书计时，不授予 iframe 直调后端；GET /api/cards/detail 的 scriptSourceVersion 仅作版本标识，不构成授权。 |

### 记忆与楼层

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/usage` | 读/探针 | `sessionId`（query, string, 必填） | 200 `application/json; charset=utf-8`；字段：`attempts`、`activity` | 400 缺会话 ID，404 会话不存在，500 读取失败 | 最近 100 次请求与最近 100 个剧情运行分列；无痕/草稿均为空数组，未知计数或金额为 null。 |
| `GET /api/memories` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`query`（query, string, 可选）：英文整词或中文短语检索，允许零结果；命中条目可带 matchReason（phrase/term/cjk_bigram/category），空查询可管理隐藏记忆，搜索传 `includeHidden=1` 可找回隐藏条目<br>`limit`（query, integer, 可选）：返回条数，1..300，缺省 100；非法值回退默认 | 200 `application/json; charset=utf-8`；字段：`memories`, `ephemeral`, `cardId` | 400 `missing sessionId`：缺少 sessionId<br>404 `session not found`：会话不存在<br>500 `<err.Error()>`：检索记忆失败 | 只读；无痕局或灵感卡直接返回空列表并带 ephemeral=true；条目可含 sourceChapterId（归档章 ID）或 needsReview（旧楼记忆来源待复核） |
| `POST /api/memories` | 写 | JSON `sessionId,id,revision,action`；replace 另需 content,reason；lock/unlock/hide/undo | 200 ok,revision | 400 参数、409 版本/来源/动作冲突、500 写入 | 只改本局；管理列表返回 revision、history、locked、hidden、canUndo。隐藏后仅空查询可管理 |
| `DELETE /api/memories` | 写 | `sessionId`（query, string, 必填）：会话 id<br>`id`（query, integer, 必填）：记忆 id，>0 | 200 `application/json; charset=utf-8`；字段：`ok`, `deleted` | 400 `missing sessionId or id`：缺少 sessionId 或 id 非法<br>404 `session not found`：会话不存在<br>400 `临时无痕会话不写入长期记忆库`：无痕局或灵感卡禁止删除记忆<br>500 `<err.Error()>`：删除失败 | 按 session 所属 cardId 与 sessionId 范围删除一条记忆；返回 deleted 表示是否实际命中 |
| `DELETE /api/sessions` | 写 | `id`（query, string, 必填）：会话 id | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `missing id`：缺少 id 参数<br>500 `<err.Error()>`：删除失败 | 从持久化存储删除会话及其关联楼层/状态数据（无痕局不在此接口持久化路径） |
| `PUT /api/turns` | 写 | `id`（body, integer, 必填）：楼层 id，>0<br>`content`（body, string, 可选）：新正文 | 200 `application/json; charset=utf-8`；字段：`turn` | 400 `invalid turn id`：JSON 非法或 id<=0<br>500 `<err.Error()>`：楼层不存在或更新失败 | 更新楼层正文；若有 swipes 同时更新当前 swipe 内容；推进会话 updated_at 与 state_revision，使在途事务冲突 |
| `DELETE /api/turns` | 写 | `id`（query, integer, 必填）：起始楼层 id，>0<br>`truncate`（query, string, 可选）：=1 时删除 id>=该值的所有后续楼层，否则仅删该楼 | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `invalid id`：id 缺失或<=0<br>409 `<ErrHistoricalSwipeNeedsFork|ErrTurnConflict>`：历史楼层有后续楼且涉及变量/记忆快照，或会话状态版本冲突<br>500 `<err.Error()>`：楼层不存在或删除事务失败 | 删除楼层并回滚变量/世界书状态到剩余楼层快照，写入 source=turn_delete 变量事件，删除被移除楼层的记忆，同步章节，推进 state_revision |
| `POST /api/turns/swipes` | 写 | `id`（body, integer, 必填）：楼层 id，>0<br>`swipes`（body, string[], 必填）：候选正文数组，至少一项<br>`swipeIndex`（body, integer, 可选）：当前候选下标，越界由存储层校正 | 200 `application/json; charset=utf-8`；字段：`turn`, `session` | 400 `invalid payload`：JSON 非法、id<=0 或 swipes 为空<br>409 `<ErrHistoricalSwipeNeedsFork|ErrTurnConflict>`：历史楼层有后续楼且涉及状态快照，或事务状态冲突<br>500 `<err.Error()>`：替换失败 | 替换楼层 swipes 与当前下标，并把会话变量/状态恢复到该楼对应快照；写入变化记录；历史楼受保护时 409 要求先分支 |
| `POST /api/turns/swipe` | 写 | `id`（body, integer, 必填）：楼层 id，>0<br>`index`（body, integer, 必填）：目标候选下标 | 200 `application/json; charset=utf-8`；字段：`turn`, `session` | 400 `invalid payload`：JSON 非法或 id<=0<br>409 `<ErrHistoricalSwipeNeedsFork|ErrTurnConflict>`：历史楼层有后续楼且涉及状态快照，或事务状态冲突<br>500 `<err.Error()>`：切换失败 | 切换楼层当前候选并恢复对应变量快照；历史楼受保护时 409 |
| `POST /api/sessions/fork` | 写 | `sessionId`（body, string, 必填）：源会话 id<br>`upToTurnId`（body, integer, 可选）：分支到该楼层 id 为止；0 或省略表示到末尾 | 200 `application/json; charset=utf-8`；字段：`session`, `turns` | 400 `missing sessionId`：JSON 非法或缺少 sessionId<br>500 `<err.Error()>`：分支失败 | 新建一个会话并复制截至指定楼层的楼层、变量快照、状态等；不修改源会话 |

### 预设

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/presets` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`presets` | 500 `<err.Error()>`：读取预设失败 | 无持久化副作用 |
| `POST /api/presets/upload` | 写 | `files`（multipart, file[], 必填）：表单字段 files，可多个 .json 预设 | 200 `application/json; charset=utf-8`；字段：`imported`, `presets`, `settings` | 400 `<multipart 解析错误>`：非合法 multipart 或超过 32 MiB<br>400 `未识别到有效的酒馆预设 (.json) | <解析错误>`：所有文件均无法解析或入库 | 解析并 upsert 预设；把第一个成功导入的预设设为 activePresetName，并更新 settings.stylePrompt 与 temperature（若预设温度>0）；写入 SQLite 预设与设置 |
| `POST /api/presets/entries` | 写 | `name`（body, string, 必填）：预设名称<br>`entries`（body, PresetEntry[], 必填）：完整条目数组，字段见 card.PresetEntry | 200 `application/json; charset=utf-8`；字段：`preset`, `presets`, `settings` | 400 `请求格式无效`：JSON 非法或 name 为空<br>400 `<err.Error()>`：预设不存在或条目更新失败 | 更新预设条目并重算 StylePrompt；若该预设当前激活则同步保存 settings.stylePrompt |
| `DELETE /api/presets` | 写 | `name`（query, string, 必填）：要删除的预设名称 | 200 `application/json; charset=utf-8`；字段：`ok`, `presets`, `settings` | 400 `missing name`：缺少 name 参数 | 删除预设；若删除的是 activePresetName，内置同名预设存在则恢复其 stylePrompt，否则清空 activePresetName，并保存设置；删除存储错误被忽略，仍返回 200 和最新预设列表。 |

### 主控人设

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/personas` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`personas` | 500 `<err.Error()>`：读取失败 | 无持久化副作用 |
| `POST /api/personas` | 写 | `id`（body, string, 可选）：已有 id 时更新；空时新建<br>`name`（body, string, 必填）：人设名称<br>`avatar`（body, string, 可选）：data:image/... base64 头像<br>`description`（body, string, 可选）：人设描述<br>`isDefault`（body, boolean, 可选）：是否设为默认主控 | 200 `application/json; charset=utf-8`；字段：`persona`, `personas`, `settings` | 400 `请求格式无效`：JSON 非法<br>400 `<err.Error()>`：人设校验或写入失败（如名称为空） | upsert 人设；isDefault=true 时更新默认人设标记与设置默认引用，返回最新设置 |
| `DELETE /api/personas` | 写 | `id`（query, string, 必填）：人设 id | 200 `application/json; charset=utf-8`；字段：`ok`, `personas` | 400 `missing id`：缺少 id 参数<br>500 `<err.Error()>`：删除失败 | 删除人设并返回最新列表；已绑定该人设的会话回退到默认/全局人设解析 |
| `POST /api/sessions/persona` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`personaId`（body, string, 可选）：人设 id；空字符串表示解绑 | 200 `application/json; charset=utf-8`；字段：`session`, `effectivePersona` | 400 `missing sessionId`：JSON 非法或缺少 sessionId<br>400 `<err.Error()>`：会话不存在或人设绑定失败 | 更新会话 persona_id，并返回解析后的生效人设 |

### 独立世界书

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/worldbooks` | 读/探针 | `entries`（query, string, 可选）：=1 时在响应中附带完整 entries 数组 | 200 `application/json; charset=utf-8`；字段：`worldbooks` | 500 `<err.Error()>`：读取失败 | 无持久化副作用 |
| `POST /api/worldbooks/upload` | 写 | `files`（multipart, file[], 必填）：表单字段 files，可多个 .json 世界书<br>`global`（multipart, string, 可选）：=1 或 true 时导入为全局启用<br>`sessionId`（multipart, string, 可选）：非 global 且非空时把新世界书挂载到该会话 | 200 `application/json; charset=utf-8`；字段：`imported`, `worldbooks`, `session`, `externalEntries` | 400 `<multipart 解析错误>`：非合法 multipart 或超过 64 MiB<br>400 `未识别到有效的独立世界书 (.json) | <错误>`：所有文件均解析/入库失败 | upsert 独立世界书；global=true 时设置全局启用；若提供 sessionId 且非 global，把新 id 追加到会话 worldbookIds；返回更新后的会话/生效词条 |
| `POST /api/worldbooks/toggle` | 写 | `id`（body, string, 必填）：世界书 id<br>`globalEnabled`（body, boolean, 必填）：是否全局启用<br>`sessionId`（body, string, 可选）：可选，返回该会话最新生效词条 | 200 `application/json; charset=utf-8`；字段：`worldbook`, `worldbooks`, `externalEntries` | 400 `missing id`：JSON 非法或缺少 id<br>500 `<err.Error()>`：更新失败 | 更新世界书 global_enabled；若提供 sessionId 则解析其生效词条 |
| `DELETE /api/worldbooks` | 写 | `id`（query, string, 必填）：世界书 id<br>`sessionId`（query, string, 可选）：可选，返回该会话最新生效词条 | 200 `application/json; charset=utf-8`；字段：`ok`, `worldbooks`, `externalEntries` | 400 `missing id`：缺少 id 参数<br>500 `<err.Error()>`：删除失败 | 删除世界书记录；提供 sessionId 时重新解析生效词条 |
| `POST /api/sessions/worldbooks` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`worldbookIds`（body, string[], 可选）：要挂载的独立世界书 id 数组 | 200 `application/json; charset=utf-8`；字段：`session`, `externalWorldbooks`, `externalEntries` | 400 `missing sessionId`：JSON 非法或缺少 sessionId<br>400 `<err.Error()>`：更新失败 | 覆盖会话 worldbook_ids 并解析生效世界书与词条 |

### 导入导出与副脑

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/sessions/export` | 读/探针 | `id`（query, string, 必填）：会话 id | 200 `application/x-ndjson; charset=utf-8` | 400 `missing id`：缺少 id 参数<br>400 `<err.Error()>`：会话不存在或导出失败 | 无持久化副作用；成功响应带 Content-Disposition: attachment; filename="..."。 |
| `POST /api/sessions/import-jsonl` | 写 | `cardId`（multipart, string, 可选）：绑定到的目标角色卡 id；空则为灵感卡/未绑定<br>`files`（multipart, file[], 可选）：表单字段 files；也可使用字段 file<br>`file`（multipart, file, 可选）：单文件别名 | 200 `application/json; charset=utf-8`；字段：`imported`, `session`, `turns`, `sessions` | 400 `<multipart 解析错误>`：非合法 multipart 或超过 64 MiB<br>400 `请选择要导入的 .jsonl 聊天记录文件`：既无 files 也无 file<br>400 `导入 .jsonl 存档失败 | <解析错误>`：所有文件导入失败 | 为每个成功文件创建新会话与楼层（标题取文件名）；返回全部导入会话、首个会话及首个楼层列表、最新会话列表 |
| `POST /api/agent/generate-raw` | 读/探针 | `sessionId`（body, string, 可选）：可选会话上下文 id<br>`prompt`（body, string, 可选）：用户 prompt（userInput 为空时使用）<br>`userInput`（body, string, 可选）：优先于 prompt 的用户输入<br>`systemPrompt`（body, string, 可选）：系统提示词<br>`orderedPrompts`（body, array, 可选）：有序提示 [{role,content}]<br>`injects`（body, array, 可选）：注入片段 [{role,content}]，空 content 忽略，role 缺省 system<br>`model`（body, string, 可选）：覆盖模型名<br>`temperature`（body, number, 可选）：>=0 时覆盖采样温度 | 200 `application/json; charset=utf-8`；字段：`text` | 400 `invalid payload`：请求 JSON 非法<br>502 `<err.Error()>`：模型未配置、空请求或上游生成失败 | 向直连上游或 Pi 发起一次文本生成请求；不追加楼层、不修改会话变量与设置 |

### 用量与剧情活动

`GET /api/usage` 的 `activity` 按本局 `story.stage` 从新到旧列出 `{runId,story,turnId,candidateId,startedAt,endedAt,tools,truncated}`。`story` 为 `staging/committed/rejected/revoked`，未绑定的 `turnId` 为 0、`candidateId` 为空；可选 `varEventId` 只关联本次提交的变量事件，不含值，旧记录不推断。`turnId` 是存储键，不是楼号。时间为毫秒，结束未知为 0。与 `attempts` 依 `runId` 关联，两列可独立缺项，只按请求计量。

`tools` 最多 100 项，超限 `truncated=true`。每项 `{seq,kind,permission,status,startedAt,endedAt}`，按开始或拒绝游标排列。`kind` 为 `card_lore/recall_history/memory_store/update_vars/other`，`permission` 为 `read/write`，`status` 为 `running/returned/failed/cancelled/denied`。工具返回不代表剧情已提交。不返回外部 MCP 明细、调用 ID、工具参数、结果或未知工具名。运行另附非零计数 `externalPending`（等待回执）、`externalReturned`（工具报告成功，不等于剧情提交）、`externalUnknown`（未获可靠确认，不自动重放）。

## SSE 终态约定（`POST /api/chat/stream`）

- 帧格式：每条业务事件为 `data: <JSON>\n\n`，结束标记为 `data: [DONE]\n\n`；`Content-Type: text/event-stream; charset=utf-8`。
- `context_budget` 是非终态事件，`toolDetail` 仅给出请求大小估算和预留，不可累计为实际用量。超窗缩减另见 `tool_trace` 的 `context_reduce`。
- 正式局 `run_started` 携带 `runId`，启用追赶时一次发送只发一个 `send_` 游标，跨重算保持不变。断流后按本局 `runId` 和 `after` 补读事务，最多一条 `{runId,seq,status,turnId?,batches?,archived?}`。追赶的 `batches` 是已占额批数，`archived` 是已提交归档数，零可省略；`seq` 是游标内单调水位。临时计划撤销仍为 `staging`，`revoked` 只代表主剧情未提交，不代表归档未扣额，无更新返回空数组。已提交不重发，未知不重试。
- 事件 `type` 取值：`user_turn`、`run_started`、`delta`、`reset`、`tool_trace`、`context_budget`、`vars_updated`、`chapter_rollup`、`usage`、`extension_ui`、`done`、`error`。
- 成功终态：收到 `type=done`（通常含已落库 `turn`；Pi 同步命令可不含）后再收 `data: [DONE]`。只有回合事务原子提交成功后才会写入 assistant 楼与暂存的世界状态；失败仍可能留下 user 楼和审计。
- 失败终态：上游错误、协议缺成功终态（如 `response.incomplete`、`content_filter`、`length`、截断、取消）可先收到 delta，最终业务事件为 `type=error`（错误字段不可直接对外展示），随后是 `data: [DONE]`；**不得出现 `type=done`**，不得落库半截回复或提交工具调用。
- 一旦进入流式响应 HTTP 状态固定为 200，流开始前的校验错误才是 JSON 4xx/5xx（例如 `400 {"error":"missing sessionId"}`、`400 {"error":"未知的思考强度"}`、`500` 追加 user 楼失败）。
- 客户端断开或调用取消会取消回合 context：已暂存内容回滚，不产生 `type=done`，连接结束。

## 隔离示例：健康 → 建局 → 发送 → 读楼 → 变量事件与审计

按[快速入门](QUICKSTART.md)准备环境，仓库根运行：

```powershell
python scripts/devtools.py test http
```

[可执行示例](../../scripts/ptdev/checks.py) 由 [Lab](../../scripts/ptdev/lab.py) 分配回环端口、校验进程归属并隔离配置。先 GET `/api/health`，保存指向本地模拟上游的直连设置，再执行两次以下流程：

1. POST `/api/sessions`，body 为 `{"cardId":"__scratch__","title":"Synthetic stream","ephemeral":false}`；读取 `session.id`。
2. POST `/api/sessions/vars` 两次，传入 `sessionId`、JSON **字符串** `varsJson`、来源 `source=fixture`。
3. POST `/api/chat/stream`，传 `sessionId` 和合成 `content`，逐行读 SSE。
4. GET `/api/sessions/detail?id=…`、`/api/sessions/vars/events?sessionId=…`、`/api/turn/audit?sessionId=…`，复核楼层、事件及审计。

正例：`user_turn → delta → usage → done → [DONE]`，user 和 assistant 均落库。负例注入错误帧：`user_turn → delta → error → [DONE]`，只保留 user 楼。命令退出 0 表示两组断言均通过；不依赖固定端口或玩家配置。
