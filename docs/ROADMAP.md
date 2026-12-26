# Pi-Tavern 近期路线：世界状态与 Agent

**当前顺序：World State & Agent 1.0（W1–W8）。** 公开发行及版权补证暂缓。**W1 宿主存储与 W2–W4 限定范围已通过隔离专项；W5–W8 隔离合成专项在 `03df9a6` 同构建通过，尚未签收（缺口见下）。** 不自动推送、发版或更新玩家程序。

这是任务顺序，不是开工、访问私人数据、付费、委派或发布授权。运行时继续走 B 路线；本页不替代[实施依赖](IMPLEMENTATION_PLAN.md)、[架构决策](DECISIONS.md)或[验收门禁](ACCEPTANCE.md)。

## World State & Agent 1.0

[调研与来源](qa/WORLD_STATE_RESEARCH.md) → [架构与协议 v1](WORLD_STATE.md) → [任务依赖与写入边界](IMPLEMENTATION_PLAN.md) → [W 验收矩阵](ACCEPTANCE.md)。见[阶段实测](WORLD_STATE.md)。桌面单局授权的追赶归档已通过直连与随包 Pi 的 601 楼合成场景；不默认开启。下一项：W8 的两小时桌面长稳、真机物理高刷、真实重卡与付费模型/缓存/账单需另行授权。

- [x] **W1** 给每个候选独立身份和消息变量。换页、重开、分支和无痕转正不混值，不改恢复快照。
- [x] **W2** 接入 TavernHelper / MVU 消息生命周期。新增写权限默认关闭，支持范围与拒绝路径分别验。
- [x] **W3** 已知窗口和独立授权下的多批整理、二级提要与自动续聊。无额度不新增追赶请求。
- [x] **W4** 按轮追踪执行、剧情提交与费用，查看记录不重跑副作用。
- [x] **W5** 规则时钟、到期任务和分支内因果投影。仅按剧情推进时间。`03df9a6` 隔离合成通过：[桌面世界面板](../scripts/test-world-live.py) 6 动作/8 提交/2 结算/2 取消、1440 与 360 宽度、0 额外请求。已补齐卡片声明式规则解析与校验（`extensions.pi_tavern_world`）、宿主规则档案绑定、世界归属路径单写者守卫（`update_vars` / `<UpdateVariable>` / `message.initialize` / `message.replace` / `UpdateSessionVars`）与读时只读 `stat_data` 投影镜像（不回写持久化变量）。
- [x] **W6** 区分演变、纠错与台词。结构化冲突先提议，落实知情范围。`03df9a6` 隔离合成：严格视角 F1–F4 修复并过负向零泄漏回归；knowledge 写操作必填当前锚点 scope（缺失 400 `invalid_shape`、过期 409 `stale_target`）。
- [x] **W7** 单店限时信示范：取回与投递两支独立，离场角色不获取私信正文。`03df9a6`：[双路径](../scripts/test-w7-letter-e2e.py)直连与随包 `pi_rpc` 各 3 轮、每轮 22/22、轨迹一致；A 支 0 投递，B 支 2880 投递 1 次，重开额外请求 0，信使/未知视角请求体 0 命中信文哨兵。
- [ ] **W8** 双路径、双端、旧库、重卡、长稳与费用验收。`03df9a6` 隔离合成通过：[集成](../scripts/test-w8-integration.py) 251/251（Edge+WebView2 四套布局、本地 vendor 离线、旧库迁移与转正失败回滚、601 楼流式 507 采点 p50=4.2 ms/p95=4.3 ms）及 devtools、桥策略、活动/追赶/上下文/重试/用量/历史/断流与面板回归。**未验**：`scripts/desktop_soak.py --duration 7200` 两小时真机桌面长稳、物理高刷呈现（rAF 采点不能替代）、真实第三方重卡与真实付费模型回复质量、上游真实缓存命中与账单复核（须另行授权）；真实资源和费用单独授权，缺项不签收。

**待评审提案（P2，不改变 W8 顺序，须在 W8 签收后再推进）**：[主 AI 按需查资料：自主召回对照实验](AGENTIC_RECALL.md)。先比较现行机制、主动查阅与轻量提醒，再决定是否立项。在执行四组（A/B/C/D）对照前，需先补齐以下评估前置条件：

- 在 `internal/agent/engine.go` 增加默认关闭、显式开启的实验开关，解耦关键词世界书扫描、自动原文闪回（`BuildColdFlashbackTail`）、默认最多 5 条长期记忆预取（`SearchMemoriesVisibleExcludingTurn`）、工具启用（`useTools`）以及中性 `<agent_tools_guide>` 模式（省略 `deferredTitles` 偏置提示）。
- 在 `POST /api/chat/stream`（`internal/webui/server.go`）暴露受操作员权限门控的 `allowRetrieval` 参数，使严格视角检索对照可经正式 HTTP 入口运行。
- 将直连 HTTP 硬编码的 `step < 4` 工具续轮上限改为可配置，增加回合内工具输出预算守卫，并与随包 Pi RPC 工具步数上限对齐。
- 构建隔离的 601 楼合成评估夹具，并预先冻结质量、费用、延迟与安全准入/拒绝（go/no-go）门禁。

## 已有项目路线与接手规则

- **基线**：`1b1190f` 已合入三套社区界面及状态栏修复。当次记录为 Go 164 项（含分开补测）、浏览器 28 项、主题专项 4 项通过。以行为覆盖为准，不用数量抵消跳过或失败，也不把旧版成绩当新版本验收。
- **原公测准备顺序（发行暂缓）**：1 调试工具 → 2 内部 UI 接口和迁移 → 3 老卡兼容矩阵 → 4 基础视觉主题 → 5 同一候选包 B5 复验 → 6 首次公测。兼容用例从迁移前就开始写；授权核查和发行文案可提前做。第三方交互代码不阻塞首次公测。
- **交接**：每项验收后在本页勾选并附提交号、脱敏证据链接；部分完成保留空框，注明缺口及下一步。更新首行的下一项。未获授权或缺环境时标未验，不降标准。不要依赖某个 AI 的会话记忆或临时 Todo。

## 1. DevTools：先复用已有入口

现在已有 [HTTP 路由](../internal/webui/server.go)、[Web / 桌面启动入口](../cmd/pi-tavern/main.go)、[Edge 回归](../scripts/browser-regression.py)、[设置回归](../scripts/browser-settings-models-regression.py)和 [WebView2 巡检](../scripts/desktop_soak.py)。统一命令见 [DevTools 快速入门](devtools/QUICKSTART.md)，验收记录见 [DVT 实测](qa/DEVTOOLS.md)。

- [x] **DVT-1** 从路由整理人读文档和机器可读描述。列清方法、参数、响应、错误、副作用及 SSE 终态；首条示例贯穿健康检查、建局、发送、读取楼层、查变量事件和回合审计。用真实路由校验描述，区分读写操作。
- [x] **DVT-2** 统一 CLI 管理启动、状态、停止和清理。仅回环地址，独立数据目录、Pi 配置和浏览器配置，本地模拟上游、合成凭证。失败退出也清理自启动的进程，不连接玩家实例。生产默认不启用调试端口，不给卡片开放调试能力。
- [x] **DVT-3** 建可重复的合成场景库（咖啡店 MVU、多候选、长聊天、四套 UI）。封装 Edge 和桌面 WebView2 的 CDP 操作，支持按场景跑回归、切换主题、截图、DOM 与布局检查、控制台异常、网络摘要和性能采样。
- [x] **DVT-4** 输出脱敏 JSON 和明确退出码。区分变量提交、事件派发、iframe 收到、页面重绘；标明会话、楼层、候选作用域和缺失观测点。历史快照不同于实时值不等于掉同步。不得输出密钥、桥令牌或私人正文。
- [x] **DVT-5** 将可执行示例和排障索引接入 [AGENTS.md](../AGENTS.md)。让没有项目历史的编程 Agent 仅按仓库文档，从空环境启动合成场景、复现失败、验证修复、清理退出；全程不依赖 Computer Use。

## 2. 内部 UI 接口：先用自己的四套界面验证

迁移 `965a4e2` 的[接口契约与验收记录](qa/UI_HOST.md)。实际入口在 [app.js](../internal/webui/static/app.js) 和 [appearance.js](../internal/webui/static/appearance.js)。**外观由玩家选，不做按卡绑定、推荐或自动换界面。**

- [x] **UI-1** 定义版本、注册、激活、切换、卸载、异常恢复和经典界面兜底。统一菜单、面板、工具栏、弹窗、通知与资源管理。按[产品](../PRODUCT.md)和[设计](../DESIGN.md)核对约束。
- [x] **UI-2** 统一消息、历史、变量、记忆、存档操作和状态订阅。区分生成中与已提交事件，切局后拒绝旧回调，卸载时注销监听。存档与权限检查仍由宿主负责，不为主题复制聊天记录或另起渲染引擎。
- [x] **UI-3** 逐套迁移，移出主程序中的主题专属判断。经典保留原操作；磁带保留时间轴、预览、跳转和折叠；绯红保留漫画分镜与快捷菜单；晴空保留大厅、剧情舞台和聊天切换。

**验收**：桌面和窄屏在生成中切换四套界面，草稿、阅读锚点、生成和已挂载的卡片面板保持正常；收起输入区仍能看到错误。故障回退不丢剧情。每套迁移前后用相同场景对照。

## 3. 老卡兼容：把已知差异变成长期回归

- [x] **COMP-1** 对照 TavernHelper、MVU 的初始化、事件顺序、脚本宿主和跨面板同步。分别测手改、脚本写入、工具提交、失败与迟到事件。当前按楼读取的回滚快照不是可写消息变量库；先明确独立消息变量在候选、分支、回滚、重启和无痕局的语义，再按[回合约束](SESSION_LIFECYCLE.md)评审持久化方案。不支持的写入明确拒绝。
- [x] **COMP-2** 用相同合成卡跨四套界面验证 HTML、iframe 高度和生命周期、横竖图比例与放大、悬浮控件可点击、CSS 隔离、长聊天虚拟滚动与历史面板唤醒。
- [x] **COMP-3** 对照世界书激活、递归、注入位置，宏与正则的阶段、顺序和作用域。抓直连与随包 Pi 最终请求核对预设采样、工具格式、消息注入；明确报告未执行的 TavernHelper / LittleWhiteBox 请求脚本等差异。
- [x] **COMP-4** 按[安全模型](SECURITY_MODEL.md)覆盖跨会话、外来源脚本改世界书、写变量、发消息、撤权和断网 CDN 降级。每项配正常可用与越权拒绝对照，不靠解除沙箱限制换兼容。

实测 `3df1205`～`2821117`：[兼容、权限与持久化评审](qa/LEGACY_MATRIX.md)。未提供可写消息变量库。

## 4. 第三方 UI：视觉包先行

- [x] **THEME-1** 纯视觉包声明版本、资源和独立偏好；支持导入、预览、启用、卸载、恢复默认。验证非法路径、外部资源、样式越界、版本不匹配及失败回退。提供最小模板、兼容检查和快速预览。
- [ ] **THEME-2（可后置）** 单独评审第三方交互界面的隔离、最小授权、通信和安全重载。未通过独立验证前，不让外部 JavaScript 在宿主主页面执行。再提供交互示例和开发工具。

实测 `575eaad`、`f285d9c`、`e334c79`、`89257fb`：[模板与检查](PALETTES.md)、[桥权限与交互主题门禁](qa/BRIDGE_AND_THEME_REVIEW.md)。评审基于接入前的设计；外部脚本入口仍关闭。只支持经典深浅的两种强调色，不导入外部样式。

## 5. 最新 Windows 候选包：B5 尚未签收

- [ ] **RC-1** 以届时主线重建 Windows x64 [完整便携包和应用更新包](WINDOWS_PORTABLE.md)，记录提交、清单、版本和哈希，不覆盖日用入口。按[发行矩阵](RELEASE_MATRIX.md)核对支持范围。
- [ ] **RC-2** 对同一候选跑 G0–G5：干净 Windows 断网启动与首配、来源与凭证隔离、升级迁移、损坏拒绝与回退、四套界面和权限负向矩阵。复测 601 楼以上真机高刷（目标环境 240 Hz）、并发滚动、至少两小时桌面长稳及退出后的存档和进程。
- [ ] **RC-3** 取得预算和样本授权后再做真实模型 Web、桌面、直连及多张重卡交互与重启复核。逐项留证并独立签收；[RC2 / RC4 记录](qa/B5_WINDOWS_CANDIDATE.md)只作对照，模拟响应不能补签。

## 6. 首次公开测试版（暂定 v0.1.0-beta.1）

**当前聚焦范围（P1）**：先打通 Windows x64 便携公测版（`v0.1.0-beta.1`）的版权清理、候选验收与发布自动化阻塞项；多平台安装包（Windows arm64、macOS、Linux）、原生安装器、代码签名与可选自动更新明确延后至 `v0.1.0-beta.1` 之后。

- [ ] **REL-1**（P1）核清[第三方声明](THIRD_PARTY.md)列出的早期 SillyTavern 兼容实现来源、授权义务与随包许可材料：
  - 按提交 `c6b2f9c` 的净室重写结果更新 `docs/THIRD_PARTY.md`（覆盖 `internal/macros/rule_pipeline.go`、`internal/worldinfo/keyword.go`）；
  - 核查 `internal/worldinfo/worldinfo.go` 中的 `1:1 with WI_TIMED_EFFECTS` 注释与对应实现来源；
  - 锁定 `zod-yaml.min.js` 版本，并为 `internal/webui/static/vendor/` 中其余 5 个随包 JS 库（jQuery、Lodash、Showdown、Vue、Zod/YAML）补齐独立 `LICENSE-*.txt` 许可文件。
- [ ] **REL-2**（P2）准备玩家快速入门、原创示范卡、Bug 和兼容性反馈模板、实测硬件条件、已知问题和 GitHub Releases 说明：
  - **现状缺口**：`examples/` 目前仅随仓提供纯文本 `examples/cards/fog-harbor.json` 与 `examples/palettes/harbor.ptui`，缺少 [README](../README.md) 展示的交互面板与 W5–W7 世界状态示范。
  - **目标示范包**：保留 `examples/cards/fog-harbor.json` 作为零脚本纯文本基线；新增原创且沙箱安全的交互式 MVU/HTML 状态栏示范卡、W5–W7 世界状态示范卡（含 `extensions.pi_tavern_world` 与 `pi_tavern_audience`）及位于 `examples/worldbooks/` 的原创独立世界书，并同步更新 [README](../README.md)、[快速入门](QUICKSTART.md) 与自动化回归检查。
- [ ] **REL-3**（P1）候选（`RC-1`–`RC-3`）签收、授权问题解决后，另请维护者确认是否推标签和发布。准备好文件不等于获准公开：
  - **CI 发布自动化**：将 [.github/workflows/release.yml](../.github/workflows/release.yml) 从手动预检升级为标签触发（`v*`）的 Windows x64 便携包构建流程，产出 `Pi-Tavern-windows-x64.zip`、`Pi-Tavern-windows-x64-app-update.zip`、`SHA256SUMS` 与 GitHub 构建溯源证明（build provenance attestation），仅上传至 **Draft** GitHub Release，待维护者按 `REL-3` 明确批准后公开。

## 7. 公测后规划与积压项（Post-beta / Backlog）

以下能力均排在 `v0.1.0-beta.1` 之后，不阻塞 W8 签收与首次公测：

- **`--web` 局域网移动模式操作员能力对齐（P2）**：
  - **现状**：`--web` 局域网浏览器模式当前未挂载 `DesktopOperator`，导致世界状态、世界知识面板、长聊追赶、消息页写入以及流式请求中的 `strictView`/`catchupScope` 控制均返回 HTTP 403 并在浏览器端静默隐藏。
  - **计划方向**：引入默认关闭、显式开启的令牌绑定受限 Web 会话操作员（要求配置 `PI_TAVERN_WEB_TOKEN`、每会话 CSRF 请求头、严格同源 / `Sec-Fetch-Site: same-origin` 校验与登出吊销），同时保持主机管理、原生对话框及文件系统接口严格仅限桌面端；当操作员能力不可用时在界面显示明确的状态横幅提示。
- **大型卡库整理、独立世界书编辑与命名模型档案（P2）**：面向 850+ 张卡片玩家的日常工作流补齐三项高频缺口：
  - **卡库整理（`cardLibraryModal`）**：支持持久化收藏、自定义标签、排序控制（按名称、修改时间、收藏优先）以及单张受管卡片删除（`DELETE /api/cards`，严格限定仅作用于 `managedCardsDir`）。
  - **命名 LLM 连接档案**：在 `settingsModal` 与 SQLite 中支持多份命名连接档案及按档案隔离的 API Key，自动迁移现有单端点 `AppSettings`，避免切换服务商时覆盖已保存凭证。
  - **独立世界书编辑**：提供独立世界书 CRUD 与应用内词条编辑弹窗（及/或 SillyTavern 兼容 JSON 导出），保存后立即刷新当前活跃会话。
- **创作者工具补充（P2）**：WebUI 侧卡片兼容、工作区与侧车检查入口已在独立 WebUI UX PR 中推进，此处不重复；公测后剩余创作者工具聚焦 CLI 卡片校验与无损 `.charx` 导出能力。

## 暂缓与分工

**Phase 1 只读逐卡文档工作空间已与 OS 沙箱解耦**：Go 宿主通过统一契约（`workspace_list` / `workspace_read` / `workspace_search`）提供受限只读访问，覆盖逐卡目录（`data/cards/<cardId>/workspace/`）、`.charx` 附带文本资料与已批准 Skill 引用资料，无需放开 Pi 内置文件系统或 Shell 工具。可写工作空间、工作 Agent 及相关斜杠命令仍待部署平台与 OS 隔离边界确定后推进。C 系 SDK 迁移须满足 D05。暂不接 Pi Roam，不做 DevTools MCP 封装、主题商店、在线安装、自动更新或多平台发行。

建议分工：主审负责契约、安全和独立复验；获准委派后可由 DeepSeek 做实现、迁移和回归；重复验证交给脚本。维护者决定体验取舍、预算、重大架构变化和发布。实现者自测不替代独立验收。
