# Pi-Tavern HTTP API 参考（DVT-1）

> 机器可读清单：[`http-api.json`](http-api.json)。本文件与清单均由 `scripts/check_http_api.py` 对照 `internal/webui/server.go` 自动校验：漏项、重复、非法方法/路径、缺少响应或 SSE 终态说明、Markdown 漏记路由都会非零退出。

## 全局约定

- 启动入口：`cmd/pi-tavern --web 127.0.0.1:4329 --data-dir <隔离目录>`，默认地址 `http://127.0.0.1:4329`。
- 隔离与鉴权：全部持久化数据写入 --data-dir；角色卡源目录按只读处理；本地/局域网信任模型，无鉴权；不要暴露到不可信网络。
- 错误形状：除阅读偏好接口使用 text/plain、头像/NotFound 使用 text/plain 外，错误体为 {"error":"..."}。
- 跨源保护：所有 /api/* 请求 中，浏览器 Origin 非空且不等于当前 scheme://Host，或 Sec-Fetch-Site 为 cross-site/same-site 时拒绝，返回 HTTP 403 `{"error":"cross-origin browser API access denied"}`。
- 静态路由：GET /（含 /vendor/* 静态资源）由嵌入前端提供，不属于业务 API；/vendor/* 响应带 Access-Control-Allow-Origin: *。
- 读写标记：mutating=true 表示调用会修改服务端持久化或会话状态（包括 GET /api/sessions/detail 的变量自动回填）；false 表示只读查询、探测或纯外部生成调用。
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
| `GET /api/cards/detail` | 读/探针 | `id`（query, string, 必填）：卡片 ID；`__scratch__` 返回内置灵感卡占位 | 200 `application/json; charset=utf-8`；字段：`card`, `greetings`, `worldbookEntries`, `hasAvatar`, `isScratch` | 400 `missing id`：缺少 id 参数<br>404 `card not found`：GetCardPath 找不到卡片<br>500 `<err.Error()>`：解析卡片文件失败 | 无持久化副作用；响应中 card.loreEntries[].content 被清空，完整词条在 worldbookEntries 中返回。 |

### Pi 与设置

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `POST /api/pi/extension-ui-response` | 写 | `id`（body, string, 必填）：extension_ui 事件里的请求 id<br>`sessionId`（body, string, 必填）：发起请求的会话 id<br>`confirmed`（body, boolean, 可选）：confirm 对话框结果<br>`value`（body, string, 可选）：select/input/editor 的返回值<br>`cancelled`（body, boolean, 可选）：true 表示取消任何待决对话框 | 200 `application/json; charset=utf-8`；字段：`ok` | 400 `missing id or sessionId`：请求体非法、缺少 id 或 sessionId、超过 1 MiB<br>409 `dialog no longer pending`：对话框不存在、已超时或已回应 | 唤醒等待中的 Pi 扩展 UI 请求通道；不写入业务表 |
| `GET /api/pi/status` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`pi`, `effectiveRuntimeMode` | 无显式业务错误 | 按当前设置刷新内存中的 Pi 运行时来源策略；piClient 可用时探测 Pi 状态；即使 piClient 未初始化也返回 200，pi.available=false。 |
| `GET /api/pi/models` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`piModels`, `models`, `activeModel`, `pi`, `piModelsConfig` | 502 `本机 Pi RPC 未初始化`：piCli 为 nil<br>502 `<err.Error()>`：Pi RPC 模式下 ListModels 失败 | Pi RPC 模式会向本地 Pi 进程发起模型列表请求；direct 模式不请求上游、不写入设置；piModelsConfig 取值 missing/managed/manual，只读检查 <data-dir>/pi/models.json。 |
| `GET /api/settings/reading` | 读/探针 | 无 | 200 `application/json; charset=utf-8`；字段：`width`, `fontSize`, `lineHeight`, `paragraphGap`, `panelWidth` | 500 `reading settings unavailable`：读取 app_settings 失败（text/plain） | 无持久化副作用 |
| `POST /api/settings/reading` | 写 | `width`（body, integer, 可选）：正文宽度百分比，0 表示自动，或 40..100<br>`fontSize`（body, integer, 必填）：12..28<br>`lineHeight`（body, number, 必填）：1.2..2.4<br>`paragraphGap`（body, integer, 必填）：0..40<br>`panelWidth`（body, integer, 必填）：40..100 | 200 `application/json; charset=utf-8`；字段：`width`, `fontSize`, `lineHeight`, `paragraphGap`, `panelWidth` | 400 `invalid reading settings`：请求体超过 1024 字节、JSON 非法或字段越界（text/plain）<br>500 `reading settings unavailable`：保存 app_settings 失败（text/plain） | 写入 SQLite app_settings 的 reading 键（跨卡共享） |
| `GET /api/settings` | 读/探针 | `startup`（query, string, 可选）：=1 时跳过 Pi 状态探测，仅用于启动恢复 | 200 `application/json; charset=utf-8`；字段：`settings`, `effectiveRuntimeMode`, `pi`, `piModelsConfig` | 500 `<err.Error()>`：读取设置失败 | 按设置刷新内存运行时策略；未带 startup=1 且 piCli 可用时探测 Pi 状态；返回的 settings 不含明文 apiKey，只含 hasApiKey。 |
| `POST /api/settings` | 写 | `<body>`（body, object, 必填）：store.AppSettings JSON：runtimeMode, runtimeSource, providerType, baseUrl, apiKey, defaultModel, models, modelsSource, userName, userPersona, stylePrompt, activePresetName, thinkingLevel, enableZhuyinCodec, cardScriptPolicy, temperature, constantLoreMaxChars, magicContextEnabled, hotWindowTurns, rollupChunkTurns, cacheTtlSeconds, summaryModel 等 | 200 `application/json; charset=utf-8`；字段：`settings`, `effectiveRuntimeMode`, `pi`, `piModelsConfig`, `piModelsUpdated`, `piModelsNotice` | 400 `invalid payload`：请求 JSON 非法<br>500 `<err.Error()>`：保存设置失败<br>500 `写入隔离 Pi 配置失败: <err>`：Pi RPC 模式下同步托管 models.json 失败 | 保存到 SQLite app_settings；刷新内存运行时策略；当 effectiveRuntimeMode=pi_rpc 时同步 <data-dir>/pi/models.json（手工维护的文件不覆盖，返回 notice）；piCli 可用时探测 Pi 状态 |
| `POST /api/settings/models` | 读/探针 | `baseUrl`（body, string, 可选）：上游地址；留空时用已保存地址<br>`apiKey`（body, string, 可选）：上游密钥；留空仅在地址与协议匹配已存凭证时复用<br>`providerType`（body, string, 可选）：openai 或 gemini<br>`defaultModel`（body, string, 可选）：可选默认模型，用于探测上下文<br>`models`（body, string[], 可选）：可选模型名列表 | 200 `application/json; charset=utf-8`；字段：`models` | 400 `请先填写上游地址`：未提供 baseUrl 且历史设置也无地址<br>502 `<err.Error()>`：向上游拉取模型失败 | 向指定上游发起模型列表 HTTP 请求；不修改设置、不读取 Pi 缓存列表；凭证复用严格限定同一 baseUrl 且同一 providerType；地址或协议变化时不复用旧 key。 |

### 对话

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `POST /api/chat/stream` | 写 | `sessionId`（body, string, 必填）：目标会话 id<br>`content`（body, string, 可选）：用户消息正文；regenerate=true 时可空<br>`model`（body, string, 可选）：覆盖本次模型名<br>`regenerate`（body, boolean, 可选）：true 为重生成最后一楼，不追加 user 楼<br>`thinkingLevel`（body, string, 可选）：思考强度枚举；非法值返回 400；省略用设置值<br>`images`（body, array, 可选）：图片数组；解析为 MediaAttachment 存入 user 楼 stateJson<br>`images[].dataUrl`（body, string, 可选）：data:image/...;base64,... 形式的数据 URL<br>`images[].data`（body, string, 可选）：base64 数据或完整 data URL；省略 mimeType 默认 image/png<br>`images[].mimeType`（body, string, 可选）：图片 MIME，配合 data 使用<br>`images[].name`（body, string, 可选）：附件文件名 | 200 `text/event-stream; charset=utf-8` | 400 `missing sessionId`：JSON 非法或 sessionId 为空<br>400 `未知的思考强度`：thinkingLevel 非合法枚举值<br>400 `<ParseDataURL 错误>`：images 无法解析为合法 data URL<br>500 `<err.Error()>`：AppendTurn 追加 user 楼失败<br>500 `streaming unsupported`：ResponseWriter 不支持 Flusher | 若不 regenerate 且有正文或图片，先向会话追加 user 楼并发送 user_turn 事件；调用直连上游或 Pi RPC 完成生成；按模式可能触发 card_lore/update_vars/memory_store 等工具；成功时原子提交 assistant 楼、变量/世界书快照、记忆、变量账本事件与审计；可能触发章节合并和 chapter_rollup 事件；失败/取消/协议不完整时回滚回合事务，不落库半截回复；流式事件字段：type, delta, toolName, toolTitle, toolDetail, varsJson, chapter, turn, promptTokens, cachedTokens, cacheRatio, error, extensionUI。客户端断开会取消 context 并中止当前回合。 |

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
| `GET /api/sessions/vars/events` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`limit`（query, integer, 可选）：返回条数，1..200，缺省 50；非法值静默回退默认 | 200 `application/json; charset=utf-8`；字段：`events` | 400 `missing sessionId`：缺少 sessionId<br>500 `<err.Error()>`：读取账本失败 | 只读查询，支持无痕局内存账本 |
| `GET /api/turn/transactions` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`limit`（query, integer, 可选）：返回条数，1..200，缺省 50；非法值回退默认 | 200 `application/json; charset=utf-8`；字段：`transactions` | 400 `missing sessionId`：缺少 sessionId<br>500 `<err.Error()>`：读取事务失败 | 只读查询 |
| `GET /api/turn/audit` | 读/探针 | `sessionId`（query, string, 可选）：会话 id；空时查全部正式局审计，无痕局返回空数组<br>`limit`（query, integer, 可选）：返回条数，1..500，缺省 100；非法值回退默认 | 200 `application/json; charset=utf-8`；字段：`audit` | 500 `<err.Error()>`：读取审计失败 | 只读查询；含无痕局内存审计 |
| `POST /api/sessions/vars/rollback` | 写 | `sessionId`（body, string, 必填）：会话 id<br>`eventId`（body, integer, 必填）：账本事件 id，>0<br>`useAfter`（body, boolean, 可选）：false 取事件 beforeJson，true 取 afterJson | 200 `application/json; charset=utf-8`；字段：`ok`, `event`, `varsJson`, `session` | 400 `missing sessionId or eventId`：JSON 非法、缺少 sessionId 或 eventId<=0<br>400 `<err.Error()>`：事件不存在、快照非合法 JSON 对象或更新失败 | 把会话 vars_json 设为目标快照，并追加一条 source=ledger_rollback 的新变量事件（回滚本身也记账） |

### 记忆与楼层

| 接口 | 读写 | 参数 | 成功响应 | 错误 | 副作用与说明 |
|---|---|---|---|---|---|
| `GET /api/memories` | 读/探针 | `sessionId`（query, string, 必填）：会话 id<br>`query`（query, string, 可选）：全文检索关键词，空则列可见记忆<br>`limit`（query, integer, 可选）：返回条数，1..300，缺省 100；非法值回退默认 | 200 `application/json; charset=utf-8`；字段：`memories`, `ephemeral`, `cardId` | 400 `missing sessionId`：缺少 sessionId<br>404 `session not found`：会话不存在<br>500 `<err.Error()>`：检索记忆失败 | 只读；无痕局或灵感卡直接返回空列表并带 ephemeral=true |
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

## SSE 终态约定（`POST /api/chat/stream`）

- 帧格式：每条业务事件为 `data: <JSON>\n\n`，结束标记为 `data: [DONE]\n\n`；`Content-Type: text/event-stream; charset=utf-8`。
- 事件 `type` 取值：`user_turn`、`delta`、`reset`、`tool_trace`、`vars_updated`、`chapter_rollup`、`usage`、`extension_ui`、`done`、`error`。
- 成功终态：收到 `type=done`（通常含已落库 `turn`；Pi 同步命令可不含）后才允许出现 `data: [DONE]`。只有回合事务原子提交成功后才会写入 assistant 楼、变量/世界书快照、记忆、暂存工具结果与审计。
- 失败终态：上游错误、协议缺成功终态（如 `response.incomplete`、`content_filter`、`length`、截断、取消）只能收到 `type=error`（脱敏错误文本），随后是 `data: [DONE]`；**不得出现 `type=done`**，不得落库半截回复或提交工具调用。
- 一旦进入流式响应 HTTP 状态固定为 200，流开始前的校验错误才是 JSON 4xx/5xx（例如 `400 {"error":"missing sessionId"}`、`400 {"error":"未知的思考强度"}`、`500` 追加 user 楼失败）。
- 客户端断开或调用取消会取消回合 context：已暂存内容回滚，不产生 `type=done`，连接结束。

## 隔离示例：健康 → 建局 → 发送 → 读楼 → 变量事件与审计

完全使用合成上游与独立临时目录，不接触真实 `data/`、个人 Pi 配置或原始角色卡。先把服务端构建到独立路径，再运行下面唯一一个 Python 3 标准库脚本（脚本自带 OpenAI 兼容合成上游、启动服务、执行全流程并清理）：

```bash
CGO_ENABLED=0 go build -o /tmp/pt-dvt1.exe ./cmd/pi-tavern
export PT_BIN="$(cygpath -w /tmp/pt-dvt1.exe)"  # Git Bash 需要；Linux/macOS 可省略 PT_BIN（默认 /tmp/pt-dvt1.exe）
```

```python
# /tmp/dvt1_example.py — 仅 Python 3 标准库
import json, os, shutil, subprocess, tempfile, threading, time, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BASE, UP = "http://127.0.0.1:14329", "http://127.0.0.1:18790/v1"
BIN = os.environ.get("PT_BIN", "/tmp/pt-dvt1.exe")
DATA = tempfile.mkdtemp(prefix="pt-dvt1-data-")

class Upstream(BaseHTTPRequestHandler):
    def log_message(self, *args): pass
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        self.send_response(200); self.send_header("Content-Type", "text/event-stream"); self.end_headers()
        for chunk in [
            {"choices": [{"delta": {"content": "你好，"}}]},
            {"choices": [{"delta": {"content": "这是合成回复。"}}]},
            {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 12, "completion_tokens": 6}},
        ]:
            self.wfile.write(("data: " + json.dumps(chunk, ensure_ascii=False) + "\n\n").encode()); self.wfile.flush()
        self.wfile.write(b"data: [DONE]\n\n"); self.wfile.flush()

srv = ThreadingHTTPServer(("127.0.0.1", 18790), Upstream)
threading.Thread(target=srv.serve_forever, daemon=True).start()
proc = subprocess.Popen([BIN, "--web", "127.0.0.1:14329", "--data-dir", DATA])

def call(method, path, body=None):
    data = None if body is None else json.dumps(body, ensure_ascii=False).encode()
    req = urllib.request.Request(BASE + path, data=data, method=method, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.loads(resp.read().decode())

try:
    for _ in range(60):
        try:
            health = call("GET", "/api/health"); break
        except Exception:
            time.sleep(0.2)
    print("health:", health)

    saved = call("POST", "/api/settings", {
        "runtimeMode": "direct", "providerType": "openai",
        "baseUrl": UP, "apiKey": "fixture-key", "defaultModel": "mock-model",
        "models": ["mock-model"], "temperature": 0.7, "magicContextEnabled": False,
    })
    print("settings:", saved["effectiveRuntimeMode"], saved["settings"]["defaultModel"])

    created = call("POST", "/api/sessions", {"cardId": "__scratch__", "title": "DVT-1 示例", "scratchPrompt": "你是测试助手"})
    sid = created["session"]["id"]
    print("session:", sid, "ephemeral=", created["session"].get("ephemeral"), "turns=", len(created["turns"]))

    call("POST", "/api/sessions/vars", {"sessionId": sid, "varsJson": '{"hp":10}', "source": "example-seed"})
    call("POST", "/api/sessions/vars", {"sessionId": sid, "varsJson": '{"hp":9}', "source": "example-update"})

    req = urllib.request.Request(BASE + "/api/chat/stream", method="POST",
        data=json.dumps({"sessionId": sid, "content": "你好"}).encode(),
        headers={"Content-Type": "application/json"})
    events = []
    with urllib.request.urlopen(req, timeout=60) as resp:
        assert resp.headers.get("Content-Type", "").startswith("text/event-stream")
        for raw in resp:
            line = raw.decode().strip()
            if not line.startswith("data: "):
                continue
            payload = line[6:]
            if payload == "[DONE]":
                events.append("[DONE]"); break
            events.append(json.loads(payload))
    print("sse types:", [e if isinstance(e, str) else e["type"] for e in events])
    assert events[-1] == "[DONE]" and any(e.get("type") == "done" for e in events if isinstance(e, dict))

    detail = call("GET", "/api/sessions/detail?id=" + urllib.parse.quote(sid))
    print("turns:", [(t["role"], t["content"]) for t in detail["turns"]])

    ev = call("GET", "/api/sessions/vars/events?sessionId=" + urllib.parse.quote(sid) + "&limit=20")
    print("vars events:", [(e["id"], e["source"]) for e in ev["events"]])
    au = call("GET", "/api/turn/audit?sessionId=" + urllib.parse.quote(sid) + "&limit=20")
    print("audit:", [(a.get("action"), a.get("callId")) for a in au["audit"]])
finally:
    proc.terminate(); proc.wait(timeout=10); srv.shutdown(); shutil.rmtree(DATA, ignore_errors=True)
```

预期关键输出：`sse types` 末尾包含 `"usage"`, `"done"`, `"[DONE]"`；`turns` 含 `("user","你好")` 与 `("assistant","你好，这是合成回复。")`；`vars events` 含 `example-seed`/`example-update`；`audit` 列出该会话的回合审计记录。无痕局（`__scratch__` 默认 `ephemeral=true`）同样支持变量账本与内存审计，且不写正式表。
