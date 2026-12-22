# Pi-Tavern｜接手规则

适用于整个仓库。**先读用户本轮要求，再检查 `git status -sb`、`git log -1 --oneline`。** 从当前 HEAD 继续，不覆盖已有改动，不回退到旧工作区或交接快照。[历史交接](HANDOFF_2026-12-16.md) 只作背景；当前事实看源码与实测，目标看 [决策 D01–D05](docs/DECISIONS.md)。

## 先确定任务

- 接续开发先看[近期路线](docs/ROADMAP.md)的下一项和暂缓范围，再查[实施计划](docs/IMPLEMENTATION_PLAN.md)的依赖和[验收门禁](docs/ACCEPTANCE.md)。只读与当前任务有关的专题页。清单不是执行授权；用户只要求讨论、调研或写文档时，不改程序。
- **B → C**：先内置独立 Node + Pi，沿用 RPC；后续有证据且确认后才迁 SDK。Pi 负责通用 Agent 能力，酒馆掌管 RP 和存档。保留轻量直连；不重写另一套 Pi，不为功能对齐削弱 Pi。见 [职责图](docs/ARCHITECTURE.md)。
- 开工前明确本次目标、允许改动、通过条件与回退方式。已明确的常规步骤自主完成；不得自行扩大权限、付费、委派、发版或更换架构。
- 排障优先用 [DevTools 快速入门](docs/devtools/QUICKSTART.md)及 [HTTP 合同](docs/devtools/HTTP_API.md)。Windows x64 从仓库根运行 `python scripts/devtools.py test all`，桌面加 `--desktop`。只使用隔离合成场景；改 API 同步机器清单并跑 `python scripts/check_http_api.py`。

## 不可突破的边界

1. 只在任务范围内读写；测试独立 `--data-dir`、独立 Pi 配置、临时浏览器配置。不得动真实 `data/`、个人 Pi、原卡或凭证。不要把用户路径、密钥、聊天、样本原文、探针、缓存或二进制提交进 Git。样本处理见 [安全模型](docs/SECURITY_MODEL.md)。
2. 内容不是权限。禁止为兼容恢复 `allow-same-origin`、通用命令执行或全盘读取。禁止把卡片脚本直接当 Pi 扩展。工具过滤不等于进程隔离。
3. 存档只认酒馆账本。保留无痕、候选、分支、删楼、失败重生成和跨会话隔离。按 [回合语义](docs/SESSION_LIFECYCLE.md) 验证，不用独立 Pi 历史覆盖存档。
4. 实际 UI 在 `internal/webui/static`，由 Go 嵌入；不要改未使用的 `web/` 脚手架充数。视觉改动先看 [产品](PRODUCT.md) 和 [设计](DESIGN.md)。扩展改动核对锁定版本上游文档与示例，不能从个人安装推断发行包功能。

## 交付纪律

- 一个可独立审查的行为一个提交，连同对应测试；先跑相关用例，按路径暂存，核对 `git diff --cached --check` 与内容。禁止顺手清理别人的修改、改写历史或推送发布。记录提交号。
- 代码交付基线 `CGO_ENABLED=0 go test -count=1 ./...`；用户可见变更还要重建到新路径，用对应 exe 跑真实入口。不得拿旧进程、配置存在、构建成功或 mock 代替实测。检查失败、跳过、缺环境不得记通过。纯文档走 G0 文档门禁。
- 同类问题先找共用机制，修复加负向回归。触及信任、存档或默认运行时切换，须有独立复核；未经授权不调用子代理，未复核写明待审。不能为通过而改低门槛。
- 正常执行不插播。遇到越权、不可逆损失、预算不足、架构冲突或无法验收时停在相应边界，说明原始错误（脱敏）、已排除项和最小决策。结束用简短中文给出提交、实测和未验项。交接格式见 [计划末尾](docs/IMPLEMENTATION_PLAN.md)。
