# 验收门禁

每项分别标记 **通过 / 失败 / 未验 / 不适用（注明原因）**。后一个门禁不能替代前一个。仅文档变更执行 G0 文档部分；其余按 [任务依赖](IMPLEMENTATION_PLAN.md) 选用。下列 G1–G5 含待开发的测试要求，不是假定已有脚本。

## G0｜既有基线

**文档**：检查仓库内相对链接、代码路径、命令参数、阶段依赖、现状与目标是否分开；`git diff --cached --check`、`git diff --cached --stat` 后检查暂存内容。没有程序改动不声称功能已验收。

**代码**：从仓库根执行。Go 版本看 `go.mod`（基线 1.27.3）。先跑所改包的定向测试，再全量；前端、运行时集成、服务或存储变更加下面的浏览器回归。使用独立测试账户或隔离环境，不能仅靠 `--data-dir` 隔离个人 Pi。现有 `TestLivePiRPCListModelsAndBridge` 会发现本机 Pi，缺 CLI 时可跳过；必须单列其状态。它只验列模型和在线状态。下面为 G0 配置一个仅用于枚举的本地假模型，不传入真实凭证，不用于 G1 空配置探针。**已知红灯**：`c0d7dbb` 在干净 Pi 1.3.0 上执行到此用例会失败，原因与对照见 [B0 前置证据](RUNTIME_DESIGN.md)。不要用个人 profile、跳过测试或移除隔离来制造绿灯。无 Pi 的直连环境即使全量测试成功，也要标出该用例跳过。

Windows PowerShell，需 Edge、Python 和 `websocket-client`。在临时测试终端执行；命令失败即停。产物路径每次唯一，不覆盖正在运行的 exe。

```powershell
$env:CGO_ENABLED = '0'
$qa = Join-Path ([IO.Path]::GetTempPath()) ('pt-qa-' + [guid]::NewGuid())
New-Item -ItemType Directory -Path $qa -ErrorAction Stop | Out-Null
$env:PI_CODING_AGENT_DIR = Join-Path $qa 'pi'
New-Item -ItemType Directory -Path $env:PI_CODING_AGENT_DIR -ErrorAction Stop | Out-Null
$fixture = '{"providers":{"pt-qa":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai-completions","apiKey":"fixture-only","models":[{"id":"probe","name":"QA probe"}]}}}'
[IO.File]::WriteAllText((Join-Path $env:PI_CODING_AGENT_DIR 'models.json'), $fixture)
$exe = Join-Path $qa 'pi-tavern-qa.exe'
go test -count=1 -v ./...
if ($LASTEXITCODE) { throw 'Go regression failed' }
go build -o $exe ./cmd/pi-tavern
if ($LASTEXITCODE) { throw 'Build failed' }
Get-Item $exe | Select-Object FullName,Length,LastWriteTime
Get-FileHash $exe -Algorithm SHA256
python scripts/browser-regression.py --binary $exe
if ($LASTEXITCODE) { throw 'Browser regression failed' }
```

基线 `scripts/browser-regression.py` 用真实 exe、独立数据库、无头 Edge、**直连本地 SSE 样本**。至少保留 9 项行为：历史画布、iframe/API 权限、非 HTML 围栏与 vendor 跨域、编辑焦点滚动、失败重生成、流式与最终面板、跨会话竞争、三种视口、脚本宿主异步写入。不能以这个结果代替 RPC、真模型或桌面 WebView。B 集成后须另测完整包，不能只拷出 Go exe。

## G1｜分发探针和独立启动

- 固定 OS/架构、构建版本、依赖清单与哈希。干净 Windows x64、无全局 Node/Pi/npm、无个人配置、断网，解压到含空格与中文的路径，从不同 cwd 启动。验证实际 Node 和 CLI 位于包内；给 PATH 放测试哨兵，不能被调用。首次启动不要求安装、不弹终端、不下载依赖。
- B0 使用随包 Node 和清单中的 CLI 入口，按行发送 `{"id":"probe-1","type":"get_state"}`，匹配成功响应；再发 `get_available_models`，验证协议响应和受控测试扩展确实可用，不要求真实密钥。关闭 stdin 后检查残留进程。B1 起改由**打包后的酒馆入口**重做，并核对 `/api/pi/status` 与 `/api/pi/models`。握手和列表均不算生成成功。
- 对照 Go 单文件、完整压缩包、解压目录、仅应用更新包的实际字节数；同机记录首次启动和至少 5 次独立进程重启的中位数/最大值。分别量进程启动到协议就绪、界面可操作、首个模型列表；记录空闲 60 秒后整棵进程树的私有内存、峰值、退出后残留数。不可把热启动写成冷启动或把 JS 堆当总内存。
- B1 起再测缺文件、清单不符、只读安装目录配独立可写数据目录、用户未选个人 Pi 但系统已装 Pi。失败须可诊断，不能回落到个人环境。

## G2｜权限和运行时隔离

| 输入或故障 | 必须观察到 |
|---|---|
| 合成个人 HOME、父级 Skill、测试扩展、环境哨兵和未批准 MCP 启动标记 | 专用环境不读入这些资源，不启动未批准命令；检查访问记录、请求与标记，不用真实秘密 |
| 恶意卡片文本、过期 iframe、错误令牌、旧回合工具回调 | 提示无法授权；跨局与过期操作拒绝，目标库和假外部服务无副作用，有脱敏原因 |
| 直接调用、预设代理、嵌套工具、MCP、延迟发现、原始生成访问同一受限操作 | 每条已支持路径逐条拒绝；不支持的路径不可达，不得绕过策略 |
| 同名替换工具、撤权、切卡、无响应或过期确认 | 不执行未批准版本；已撤权能力失效；交互不死锁，不默认同意 |
| UI、SSE、导出、错误、日志及临时文件 | 不出现哨兵凭证、桥令牌或无痕正文；不得让未授权 Web 客户端控制主机 |

启动项从 B1 执行；新增调用路径必须在暴露前完成对应负向测试。工具拒绝只证明策略有效，不等同于系统级沙箱。

## G3｜回合、故障与存档

- **协议**：用可控样本覆盖乱序响应、分帧、`handled`、`agent_end` 后重试、重复终态、子进程异常退出、取消后迟到事件。SSE `data: [DONE]` 是传输结束，**不是**业务 `type: done`。失败不得有成功提交；不得重复追加、无限等待或污染下一局。
- **正式入口**：`POST /api/sessions` 建合成会话，`POST /api/chat/stream` 发 `sessionId/content/model`，采集 `user_turn`、`delta`、`tool_trace`、`usage`（按实际支持）、`done/error`。刷新并重启，用 `/api/sessions/detail`、`/api/sessions/vars/events`、`/api/memories` 与实际 UI 交叉核对，不能只看模型说“已完成”。
- **失败注入**：变量改写、记忆新增和遗忘各自成功后，分别在完成前取消、上游失败、版本冲突。对比前后快照，旧事实保留、新事实不泄漏；允许保留已保存的用户楼。失败重生成原回复不变。A 取消后立即发 B，A 迟到不能写 B；提交后断流再打开不能重复执行。
- **历史矩阵**：正式局与无痕局分别测 Swipe A→B→A、分支后各改一值、删楼/截断、回滚再回滚、旧楼编辑和转正。逐项按 [历史语义](SESSION_LIFECYCLE.md) 断言；同卡另一会话和另一卡作为负对照。检查临时局关闭后正式库不新增剧情。
- **请求对照**：同样本比较直连与 Pi 实际发出的脱敏 payload，覆盖预设顺序、工具结果、图片、动态召回、前缀稳定及空闲归档。区分不支持与回归。对照 `TestMagicContextRollupDeferredUntilCacheTTLIdle` 和 `TestLongTermMemoriesAutoRecalledInDynamicTail`，不从命中率猜请求相同。

## G4｜能力可用，不只存在

- 真实 Pi 扩展触发 `select/confirm/input/editor`，各验接受、取消或超时，核对 ID 与返回值；通知类不阻塞，切换后旧答复无效。
- 新环境用一份批准的 Skill 和本地无害 MCP 测试服务跑 [月末结算样本](EXTENSION_MODEL.md)。合成输入：初始余额 100，售出 3 杯、每杯 12，Skill 独有规则为每杯扣 2；余额应为 **130**。验证闲聊不加载全文、结算时确实读取、工具收到参数、模型得到结果、HUD 与账本一致。不能把规则预埋到用户消息或宿主；撤权后不能再写。独立替换规则为扣 3，从同一初始状态得到 **127**。
- 逐个实调四个宿主工具与 `preset_tool`，比对调用参数、来源、返回值和持久化变化。缺字段、未知工具、依赖缺失、服务掉线有明确失败。不能以 `get_commands` 或工具列表代替调用。

## W 系列专项门禁

**状态：W1 宿主存储、W2–W4 限定范围通过隔离专项；W5–W8 隔离合成专项通过，未签收（缺口见下）。** 这是 [World State & Agent 设计](WORLD_STATE.md) 的实现验收表，不是 G0 文档检查结果。按[前置条件](IMPLEMENTATION_PLAN.md)逐项附证。W 实现均过 G0 代码基线；触及权限、提交或工具的分别加 G2、G3、G4 和独立复核。运行时装配变动再加 G1。W8 不取代 G5，也不自动授权发版。

**判据。** 同一新构建、独立数据目录和 Pi/浏览器配置、仅合成输入与本地回环服务。对照正式 UI 或 HTTP/SSE 响应、重开后 SQLite 行和业务版本、最终发往回环上游的请求数量与内容断言。无痕另查内存结果和正式库、缓存、日志零增量；证据只保留分类、数量和合成哨兵是否命中。失败时业务状态不得部分提交；已保存用户楼、此前已提交的独立批次、拒绝审计及已发生的费用分列。每项需有成功对照，不能靠全拒绝通过。

| 门禁 | 必测动作与通过条件 |
|---|---|
| W1 身份与事务 | 第 20 楼同文两候选 A=118、B=125，A→B→A 后重开仍为 118；换序不混值，替换不复用 ID。分别验证无行快照、无快照、显式 `{}`、开场多页与用户楼；快照及整局变量不被写坏。两个连接同版本竞写仅一次生效；同操作同参重放不增行，异参拒绝；无关页写不打断生成，读集已变则冲突。 |
| W2 兼容与撤权 | 对比 `latest` 与末尾 system 的 `-1`、混合作用域、越界、非选中页、旧楼 `needs_fork`。已授权写入一次且三种刷新策略均落库；跨帧、双窗口、重挂载、切局、A→B→A、解析中撤权再授权、400 ms 迟到回调均无写入。另验 EJS 消息写别名仍拒绝、合法 chat 写仍可用、基础 MVU 与 Zod 支持逐项标注。 |
| W3 预算 | 直连和随包 Pi 分别验证 65/101/601 楼，窗口未知、65536、8192；固定 35 次计划在余额 8 时新增调用 0，足额时按第一层、第二层、主请求、重试分账。按实际序列化重算，不强制真实分词等于算例。无授权、必要输入过长、单楼尾部哨兵、停用章、重叠、摘要变长、最后一批仍超窗、批间改旧楼或切候选、过期/换端点、并发抢最后一个额度、断电遗留 pending 各验一次。完整覆盖无重复；停止有原因，不递归重试。 |
| W4 执行 | 同 `runId+callId` 异参拒绝；同请求四次用量只计一笔，不同请求同量各计一笔。工具成功后取消、上游失败、提交前改版本、提交后断流和外部派发后强退分别注入。前者不显示已提交，已提交者重开只读，未知外部结果不重放。检查活动面板、追踪 SSE、审计和诊断导出无原始正文、凭证、绝对路径或隐私哨兵。 |
| W5 时钟 | 检查同刻稳定顺序、跨多次到期、重复触发、超限回滚、取回取消、切候选恢复时钟、重启不追现实时间；按事件重建与快照投影一致。变量回滚再回滚只追加变量事件；补偿不能跨支。 |
| W6 事实 | 同一偏好变化、亲属纠错、撒谎台词产生三种不同结果。锁定事实、失效证据、拒绝及竞态提议不改权威值。给私信植入唯一哨兵：获准视角可见，离场/未知在场视角在宏、世界书、工具、历史、召回、两级摘要、缓存、活动视图及两路最终请求均无哨兵，不能只检查模型回复。 |
| W7 示范 | 第 1440 分钟分支，推进到 4320：A 取回后投递 0，B 于 2880 投递 1 次；信文不进信使请求。两支回看、重开、切候选、结算的额外调用均为 0。相同输入独立跑至少三次，扣除生成 ID 与真实时间后业务轨迹一致。 |
| W8 集成 | 同构建跑 Edge 和桌面 WebView2、四套布局、老卡合成夹具、长聊与断网回退；复测 G3 历史矩阵和下述迁移故障。按 G5 的真机高刷与至少两小时桌面长稳重新取数。另列已授权真实重卡、模型回复质量、缓存命中、调用与账单；缺样本、费用授权或环境标未验，不签完整通过。 |

**W5–W8 隔离合成实测（2026-12-25，`03df9a6` 同构建 `dist/world-dev/w8-rc.exe`）。** 基线：Go 全量 582 项通过，外部 Pi 专项 4 项另跑通过；HTTP 合同 69/69 + 13 项单测；浏览器回归 33/33；[世界面板](../scripts/test-world-panel.mjs)与[知识面板](../scripts/test-world-knowledge-panel.mjs) JS 单测通过。全部为隔离合成输入与本地回环上游，未推送、未替换日用程序。

- **W5 通过（隔离合成）。** [桌面世界面板](../scripts/test-world-live.py)（WebView2）6 动作、8 提交、2 结算、2 取消，1440 与 360 宽度，额外请求 0；已补齐卡片声明式规则解析与校验（[spec_test.go](../internal/world/spec_test.go)、[world_spec_test.go](../internal/card/world_spec_test.go)）、单写者字段归属守卫与读时只读 `stat_data` 投影镜像（[world_spec_test.go](../internal/store/world_spec_test.go)、[w5_world_rules_test.go](../internal/agent/w5_world_rules_test.go)）。
- **W6 通过（隔离合成）。** 严格视角 F1–F4 已修复并过负向零泄漏回归（[视图隔离](../internal/agent/world_view_test.go)、[只读检索白名单](../internal/agent/strict_view_allowlist_test.go)、[Pi 严格视图](../internal/pirpc/strict_view_test.go)、[Pi 白名单](../internal/pirpc/strict_view_allowlist_test.go)）；knowledge 写操作须带当前锚点 scope，缺失 400 `invalid_shape`，复用旧 scope 或未签发 scope 为 409 `stale_target`。
- **W7 通过（隔离合成）。** [限时信双路径](../scripts/test-w7-letter-e2e.py)直连与随包 `pi_rpc` 各 3 轮、每轮 22/22 检查，扣除生成 ID 与真实时间后轨迹一致；A 支投递 0，B 支 2880 投递 1 次，重开额外请求 0；信使与未知视角的原始 HTTP 请求体 0 命中私密信文哨兵。
- **W8 部分通过。** [集成脚本](../scripts/test-w8-integration.py) 251/251：Edge 与 WebView2 四套布局 1440/1280/1024/360 无溢出、无 console 错误；老卡多开场/InitVar/MVU/世界书合成夹具；18 份本地 `/vendor/*` 均 200 且离线无外网；旧库迁移完整性与转正失败注入回滚不留半份、不复制费用；601 楼流式滚动 507 个 rAF 采点 p50=4.2 ms、p95=4.3 ms、liveFrames≤2、DOM 行≤14。[DevTools](../scripts/devtools.py) `test all`（Edge+Desktop）、[桥策略](../scripts/test-bridge-policy.py)（Edge+Desktop）、[活动双路径](../scripts/test-activity-live.py) 92/92、[追赶](../scripts/test-catchup-live.py)与[长聊追赶](../scripts/test-catchup-long.py)（601 楼 / 8192 窗口双路径）、[上下文](../scripts/test-context-budget.py)、[重试](../scripts/test-budget-retry.py)、[用量](../scripts/test-usage-live.py)、[历史](../scripts/test-memory-history.py)（含前版 exe）、[断流](../scripts/test-disconnect-live.py)及活动/预算面板均通过。**未验/未授权**：两小时真机桌面长稳（`scripts/desktop_soak.py --duration 7200`）未跑；rAF 采点不能替代真实屏幕高刷呈现；真实第三方重卡、真实付费模型回复质量、上游真实缓存命中率与账单复核须主人另行授权。缺项保留未验，不签完整通过。

**迁移故障必测。** 隔离副本旧库→新库→旧程序只读副本或恢复旧备份→新版；各阶段记录结构版本、行数、候选映射、完整性与分支引用。注入增表中断、映射缺项、转正中途失败及切换后迟到写；失败不留半份，临时局仍可用。重开、重试不重复迁移、不沿用授权或复制费用，另局与另卡均不变。

**已有入口只作回归起点。** 使用 G0 生成的新 exe、核验过的隔离随包运行树与可信旧版副本。`python scripts/devtools.py test all` 与追加 `--desktop` 分别执行；[桥策略](../scripts/test-bridge-policy.py) 传 `--binary`，桌面加 `--desktop`。以下脚本分别传 `--binary` 与 `--runtime`：[历史](../scripts/test-memory-history.py)（回退加 `--previous-binary`）、[上下文](../scripts/test-context-budget.py)、[重试](../scripts/test-budget-retry.py)、[用量](../scripts/test-usage-live.py)。新接口同步 [HTTP 合同](devtools/HTTP_API.md)与[机器清单](devtools/http-api.json)，运行 `python scripts/check_http_api.py`。现有脚本不能证明新增表、事件、授权或知情过滤通过，需补真实入口负向用例。

## G5｜发布候选，非发布授权

1. 新安装、原直连、旧自动、显式外部 Pi 分别验证模型来源、保存、重启与迁移。演练损坏更新、断电中断和回退；保留用户数据，程序更新不强制重下未变的运行时。每个声明支持的平台都需要对应产物证据。
2. 用获准的真实模型、固定样本与预算，从打包后的 Web 和桌面 WebView 实际发送，验证短/长流式、工具、多模态（支持时）、停止、失败恢复、重生成及跨会话。直连单独复测。记录实际来源、模型 ID、首字/总耗时、调用数、用量及落库结果，禁止记录 key 或原始私聊。
3. 多张授权重卡覆盖多开场、MVU、异步变量、预设脚本、状态栏和历史 iframe。至少一轮真实交互后重启复核。断网区分本地 vendor 与第三方 CDN，明确降级，不声称所有脚本离线可用。
4. 对比升级前后同机同样本：601 楼以上、真实高刷显示、长文滚动与流式并发；记刷新率、分辨率、帧间隔 p50/p95/max、超过 8.33ms 比例、活跃行/iframe 和进程树内存。rAF 不是实际呈现帧率，无头不能证明高刷。桌面连续运行至少 2 小时，重复切局/停止/恢复，记录内存趋势、卡死、孤儿进程和结束后数据一致性。未执行项保留未验。
5. 提供独立复核结论、每项证据与剩余风险。无授权不执行付费测试、对外上传、推 tag 或生产切换。测试资源不可得时明确阻塞，不用 mock 补签。
