# B5 运行时分发与来源策略记录（2026-12-20，部分通过）

范围：默认随包运行时发现、旧配置来源策略迁移、来源与能力展示。未改发行默认为强制直连或强制外部 Pi，未推 tag、未发包、未对外上传。

## 已验证

- 随包自动发现：可执行文件同级 `runtime/<os>-<arch>/<version>` 中仅一个版本时自动选为 `bundled`；`runtime/active.txt` 可显式指向版本子目录用于升级/回退；多个版本无指针、指针指向缺失目录、清单/文件损坏均明确报错并停止，不回退个人 Pi（`TestDiscoverPackagedRuntimeRootAndVersionPointer`、`TestResolveBundledRuntimeValidAndFailClosed`）。
- 打包入口实测（未设 `PI_TAVERN_PI_RUNTIME` / `PI_TAVERN_PI_BIN`）：`dist/pi-tavern-dev.exe --web ... --data-dir <隔离目录>` 的 `/api/pi/status` 返回 `source:"bundled", version:"1.3.0", nodeVersion:"22.21.0", effectiveRuntimeMode:"pi_rpc"`；`/api/settings` 返回新默认 `runtimePolicyVersion:1, runtimeSource:"auto"`。
- 旧配置迁移：没有 `runtimePolicyVersion` 的旧设置行加载后保持 `runtimePolicyVersion:0, runtimeSource:""`（沿用旧外部/个人 Pi 解析），保存无关字段不静默升级；显式提交版本策略后才切换为随包优先（`TestLegacyRuntimeSettingsPreserveSourceUntilExplicitMigration`）。
- 能力展示：`/api/pi/status` 返回已批准资源计数（扩展、Skills、模板、MCP 是否配置）与宿主工具列表；前端设置面板显示来源、版本、Node、资源计数和工具；来源下拉支持自动（随包优先）、仅随包、仅外部。
- 来源切换：保存来源策略时若运行时策略变化会先停止旧 Pi 进程树，再由下一次请求按新策略启动。

## 验证命令与产物

- `CGO_ENABLED=0 go test -count=1 ./...` 全通过。
- `PYTHONIOENCODING=utf-8 python scripts/browser-regression.py --binary dist/pi-tavern-dev.exe` 9 项全 PASS。
- 构建 `dist/pi-tavern-dev.exe`（2026-12-20 16:06，SHA-256 前缀 `8f05d787e2a61430`）。

## 仍未签（B5/G5）

- 未在 Windows Sandbox 用默认自动发现（不设环境变量）复跑空机器桌面首用；B1 的 Sandbox 记录使用显式环境变量指定随包树。
- 未用两份真实运行时完成升级/回退与断电中断演练（目前仅有版本指针/损坏 fail-closed 的合成测试）。
- 未完成 G5 要求的真实模型固定样本 Web+桌面 WebView 验收、多张授权重卡重启复核、2 小时桌面 soak 与真机高刷复测；无独立复核结论。
- 发布矩阵/构建脚本与最终说明仍待补齐；未经确认不切发行默认、不推 tag、不发包。

## 补充验证（2026-12-20 16:xx）

- 干净 Windows Sandbox（`WDAGUtilityAccount`、无全局 Node/Pi、PATH 仅系统目录、断网、无 `PI_TAVERN_PI_RUNTIME`/`PI_TAVERN_PI_BIN`/`PI_CODING_AGENT_DIR` 环境变量）：把 `pi-tavern-dev.exe` 与 `runtime/windows-x64/pi-1.3.0-node-22.21.0` 放到映射输入目录解压后的 `C:\ptb5`，独立数据目录 `C:\ptb5data` 启动 Web 入口。`/api/pi/status` 返回 `available:true, source:"bundled", version:"1.3.0", nodeVersion:"22.21.0", effectiveRuntimeMode:"pi_rpc"`；`/api/settings` 返回 `runtimeSource:"auto", runtimePolicyVersion:1`；`nodeOnPath:false, piOnPath:false, envRuntimePresent:false, envBinPresent:false`。能力计数为 0 扩展/0 Skills/0 模板/未配置 MCP，宿主工具列表为 `card_lore/update_vars/recall_history/memory_store/preset_tool`。
- 升级/回退/损坏演练（`python scripts/runtime/rollback_drill.py`，真实构建 exe + 两份硬链接运行时 v1/v2，无环境变量覆盖）：`active.txt` 指向 v1、v2 均 `source:"bundled"`；删除 v2 的 `node/node.exe` 后重启解析 fail-closed（`available:false`，错误为 Node 校验失败，不回退个人 Pi）；指针切回 v1 后恢复 `available:true, source:"bundled"`，输出 `ROLLBACK_DRILL_PASS`。
- 发布矩阵与构建入口草稿见 [发布矩阵](../RELEASE_MATRIX.md)；仍未签真实模型/多卡重启/2 小时 soak/真机高刷与独立复核。

## G5 真实模型样本（补充，2026-12-20）

- 用最新 `dist/pi-tavern-dev.exe` 在隔离目录启动，不设运行时环境变量；`data/pi/models.json` 只写入授权的 `one` 提供方与 `deepseek-flash【神秘】`（密钥仅在临时隔离目录，验证后删除）。设置 `runtimeMode:pi_rpc`、`runtimeSource:auto`、`runtimePolicyVersion:1`，`/api/settings` 回报 `effectiveRuntimeMode:pi_rpc`、`pi.source:bundled`。
- 真实 `POST /api/chat/stream` 发送「只回复四个字：真实正常」：2.57 秒返回 2 个 delta，正文「真实正常」，会话落库 2 楼，最后一楼正文「真实正常」。说明打包 exe + 随包 Pi 的真实模型生成链路可用。
- 该样本只覆盖真实模型短回复与落库；多张真实重卡重启复核、桌面 WebView 手工走查、2 小时桌面 soak 与真机高刷复测仍未完成，仍不签 G5 全过。无独立复核。

## G5 重卡/桌面/高刷补测（2026-12-20）

- 五张授权真实卡（`蔚蓝星区的观星者们`、`繁星物语`、`咒术回战`、`【pjsk】初音未来 缤纷舞台`、`赤岭 炼`）用最新打包 exe + 随包 Pi + 授权真实模型 `one/deepseek-flash【神秘】`，隔离目录、不设运行时环境变量：逐卡真实发送均返回「收到。」，会话记录 3 楼（开场白+用户+回复），vars 可读；停止并重启服务后逐卡复查楼层数与最后回复不变，5/5 通过。
- 桌面 WebView（同一隔离数据目录）实际打开：窗口列出 5 张卡与 5 个会话，底部徽章显示「随包 Pi · 在线」，模型显示 `deepseek-flash【神秘】`；在 `蔚蓝星区的观星者们` 会话通过真实输入框发送「只回复两个字：桌好」，收到并落库「桌好」，楼层从 3 增到 5，状态栏出现 `缓存 2.2% (41.0k)`。
- 桌面 WebView 观察到的未解项：该卡的默认目录开场白内嵌 `S.A.M.` iframe 显示红色 `Error: Cannot read properties of undefined (reading 'location')`；同一页无头日志显示它请求的 `three.js`（cdnjs / unpkg）被边缘追踪防护拦截，原因尚未最终确认，记为 G5 未签项（第三方 CDN 边界）。
- 真机高刷：显示器 2560×1440@240Hz；非无头 Edge 1440×900，601 楼会话，虚拟列表活跃行 6、DOM 节点 543、iframe 2、JS 堆 5,997,162 字节；4 秒 956 帧，rAF 240.0fps，帧间隔 p50 4.2ms / p95 4.3ms / max 4.4ms，超过 8.33ms 为 0%。
- 2 小时桌面 soak 已启动后台自动化（`scripts/desktop_soak.py`，真实桌面 WebView + 本地夹具 SSE，重复切换会话/发送/停止/重生成，记录 JS 堆、DOM、进程树 RSS 与孤儿进程），输出 `dist/soak-2h/`；本次记录时尚未满 2 小时，结果待跑完后核对，不能预签。
- 独立复核仍未进行。

## 2 小时桌面 WebView soak 结果（2026-12-20 16:39–18:39）

- 命令：`python scripts/desktop_soak.py --binary dist/pi-tavern-dev.exe --duration 7200 --out dist/soak-2h`，真实桌面 WebView（WebView2 + 随包 Pi RPC 启动路径下的 `pi_rpc` 运行时，实际发送走直连夹具上游，本地 SSE，24 片段/次，0.05s 间隔）。
- 结果：`ok:true`，337 轮，耗时 7185.8s，无异常、无残留进程（结束后按命令行核对 `soak-2h` 为 0）。轮次组成：发送并等完成 112、发送后中途停止 113、重新生成 112（其中第 1 轮重生成因尚无助手楼未提交，属预期）。会话 SoakA/SoakB 楼层单调递增至 224/113。
- 资源趋势（每 15 轮采样，四分位均值）：JS 堆 4771.7 → 4808.7 → 4942.3 → 4937.7 KB（末段回落，无持续增长）；进程树 RSS 585.9 → 591.3 → 595.1 → 599.4 MB（2 小时约 +2.3%）；DOM 节点 617 稳定（491–624）；活跃消息行 10.5 → 12.3 稳定（0–13）；iframe 恒为 2。
- 数据一致性：SQLite `integrity_check` = ok；账本 `regenerate/committed 111`、`send/committed 112`、`send/revoked 113`，无 `in_progress` 残留事务；`turn_audit` 672 行；无空内容助手楼。
- 仍未闭环：蔚蓝星区卡 `S.A.M.` iframe 的 `reading 'location'` 运行时报错与第三方 three.js CDN 拦截；独立复核未做。

## S.A.M. iframe 报错修复复核（2026-12-20 19:00）

- 根因：`sandbox-bridge.js` 的 `SillyTavern.chat` 与 `getContext().chat` 直接返回 TavernHelper 形状的消息对象（只有 `message` 字段，没有 ST 原生 `mes`）。蔚蓝星区卡的 `test SAM4CORE` 脚本用 `SillyTavern.chat[i].mes` 解析 `<!--<|state|>…</|state|>-->` 状态块，取不到 `mes` 导致状态停留在空 `INITIAL_STATE`，消息 iframe 的 `UI` 脚本读到 `SAM_data.static.mc === undefined`，渲染红色 `Error: Cannot read properties of undefined (reading 'location')`。
- 修复（提交 `18a3999`）：新增 `getSTChat()`，在 `SillyTavern.chat` 与 `getContext().chat` 返回 ST 形状（含 `mes`、`is_user`、`swipe_id`、`swipes`、`send_date`、`extra` 等）；补 `eventRemoveListener`（并接到 `eventSource.removeListener`）。
- 复核：最新 `dist/pi-tavern-dev.exe`（2026-12-20 19:03，SHA-256 前缀 `d7ed2eef2e45fbd8`），隔离数据目录加载蔚蓝星区真实卡，无头 Edge 打开会话：无异常，`SAM_data.static.mc.location = "右滑|启动开局"`，`UI` iframe 正常渲染数据网格（截图为证），截图未见红色报错；`scripts/browser-regression.py` 10 项全 PASS（新增「SillyTavern.chat / getContext().chat 暴露 ST mes+is_user 形状与 eventRemoveListener」用例）。
- 仍未闭环：该卡 iframe 引用的 three.js（cdnjs / unpkg）仍为第三方 CDN 依赖，本次在线环境下加载成功；离线时属于已知外来源脚本边界。独立复核未做。

## G5 收尾补证（2026-12-20 19:10–19:45）

- **three.js 本地化**：`internal/webui/static/vendor/` 新增 `three.r128.min.js`（603,445 字节）与 `three.r128.OrbitControls.js`（26,375 字节）及 `LICENSE-three.txt`；`app.js` 的 `rewriteCardCDNImports` 把 cdnjs `three.js/r128/three.min.js` 与 unpkg `three@0.128.0/.../OrbitControls.js` 重写到本地 `/vendor/`。`browser-regression.py` 增至 11 项全 PASS（新增 three.js 探针帧：srcdoc 只含本地 vendor、无 `src="https://`，THREE 场景与 OrbitControls 可构造）。
- **蔚蓝星区卡断网 CDN 复核**：隔离数据目录 + 无头 Edge，CDP 拦截 `*cdnjs.cloudflare.com*`、`*unpkg.com*`、`*cdn.jsdelivr.net*` 后打开该卡会话：`S.A.M.` iframe 正常渲染（截图确认无红色 `reading 'location'` 报错），`S.A.M.` 面板显示状态字段（`SAM_data.static.mc.location = 右滑|启动开局`），iframe srcdoc 中 three.js 脚本地址已是本地 `/vendor/three.r128.min.js`，无外部 script src。
- **断电/升级中断演练**：`rollback_drill.py` 增加两项并跑通（`POWER_LOSS_DRILL_PASS`、`ROLLBACK_DRILL_PASS`）：
  - 打包 exe 写入会话 `PowerLoss` 与一条 `@用户` 回合后 `taskkill /T /F` 硬杀（无优雅关闭、无退出前 WAL checkpoint），重启后会话与回合完整可读，`PRAGMA integrity_check = ok`。
  - `active.txt` 指向只含 manifest 的半拷贝 v3 目录：`/api/pi/status` fail-closed（`available:false`，Node 校验失败），切回 v1 后恢复 `available:true, source:bundled`，数据无损。
- **G5 真实模型固定样本（脚本 `scripts/runtime/g5_real_smoke.py`，隔离目录、随包 Pi、`one/deepseek-flash【神秘】`，`G5_REAL_SMOKE_PASS`）**：
  - 短流式：4.26s，2 delta，回复「真实正常」，落库 2 楼一致，usage prompt 815 / cached 640（78.5%）。
  - 长回复：2.98s，213 delta，291 字，流式拼接与落库正文逐字一致，cached 77.1%。
  - 工具调用：7.02s，触发 `update_vars` trace，调用后变量落为 `affinity = 42`，回复「已设置。」。
  - 中途停止：收到首个 delta（3.33s）即断开，2.5s 后会话只有 1 条 user 回合，无半截助手楼，服务健康。
  - 重新生成两次：均成功替换最后一楼，楼层数保持 2；失败恢复：`one/no-such-model-xyz` 返回明确错误（`Pi 切换模型 … 失败: Model not found …`），换回有效模型立即返回「恢复」，楼层 3；跨会话隔离：B 会话发送后 A 楼层数不变。
  - 直连复测：同 exe `runtimeMode:direct` + OpenAI 兼容 `baseUrl` 调 `one/deepseek-flash【神秘】` 1.56s 返回「直连正常」，2 楼落库。
- **桌面 WebView（同构建 exe）**：隔离数据目录启动桌面窗口，徽章「随包 Pi · 在线」，模型 `deepseek-flash【神秘】`；输入框发送「只回复两个字：桌好」后界面回「桌好」、楼层 2、状态栏 `缓存 78.6% (0.8k)`；关闭窗口进程退出，SQLite 两楼完整且 `integrity_check = ok`。
- **最新构建**：`dist/pi-tavern-dev.exe`（2026-12-20 19:13，SHA-256 前缀 `ffac37e71e03b545`），已内嵌 three.js vendor 与桥接修复；`browser-regression.py` 11 项全 PASS。

### 仍余

- 独立复核：交由其他模型执行，尚未出结论。
- 发布产物来源签名（manifest 签名/签名分发）尚未做；不切发行默认、不推 tag、不发包。
- 除已本地化的 mvu shim、VueRouter、three.js 之外的任意第三方 CDN 模块仍依赖联网；离线时只记录控制台错误、不阻断卡面。
