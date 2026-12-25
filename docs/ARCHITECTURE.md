# Pi-Tavern 架构约束｜B → C

**已选路线，不是当前功能清单。** 实现基线 `c0d7dbb`；接手时以当前 HEAD 核对变化。开发规则见 [AGENTS.md](../AGENTS.md)，任务入口见 [实施计划](IMPLEMENTATION_PLAN.md)。

后续业务设计见 [World State & Agent 1.0](WORLD_STATE.md)。它在酒馆侧定义候选状态、整理预算、活动记录与世界事件，不改变 B → C 路线。下表保留运行时历史基线，不能作为 W 系列实现证据。

目标：玩家不必安装开发环境，就能在原有酒馆卡里使用有权限边界的 Pi 工具、Skills 和扩展。作者可以扩展玩法而不必修改 Go 主程序。老卡不需要改成 Agent 包。

| 面向 | 基线已有 | B 的目标 | C 允许改变什么 |
|---|---|---|---|
| 运行时 | 自动模式能发现本机 Pi 就走 RPC，否则直连 | 随包分发固定版本 Node + Pi，使用酒馆专属配置 | 以受控 Node 子进程中的 Pi SDK 替换 CLI 适配，仍复用 Pi |
| 上下文 | Go 组装；RPC 每轮 `new_session`，扩展替换系统提示 | 保留权威历史，补回获准的技能发现、读取和工具说明 | 通过 SDK 精细控制资源与会话，不创造第二份存档 |
| 扩展 | 四个宿主工具、`preset_tool`、外部 Pi 环境中的部分扩展 | 按来源发现、选择、执行、撤权，明确向用户展示差异 | 适配层改变，能力测试与权限不变 |
| 交付 | Go 可单文件运行；仓库发布流程未打包 Pi | 完整包无需用户预装 Pi/Node；直连仍能独立运行 | 不以更换 SDK 为发布目标 |

## 谁对什么负责

```text
桌面 WebView / Web  →  Go HTTP + SSE  →  酒馆回合协调（历史、预设、策略、提交）
                                        ├─ Runtime 适配 → Pi CLI RPC [B] 或 Pi SDK [C]
                                        └─ 直连适配 → 现有 HTTP 模型协议
Pi 工具调用 → 可信 Tavern 桥 → 当前回合的受限操作 → Go 账本
卡片 iframe → 受限前端桥 ────────────────────────→ Go 账本
```

- **Pi** 负责模型调用循环、扩展与 Skill 发现、MCP 和工具调度。子代理、搜索等取决于实际安装和授权，不能作为必备内置能力宣传。
- **酒馆** 负责角色卡、预设、宏、世界书、MVU、渲染、授权、剧情存档和记忆。Pi 可以提出操作，不能绕过宿主直接改存档。两条桥不共享凭证。
- **直连** 保留现有功能和老用户显式选择；修回归，不在 Go 重造 Pi 包管理器、MCP 客户端或完整 Agent 平台。新增领域操作优先共用宿主处理逻辑。
- **前端** 只面向酒馆 API，不解析 Pi JSONL、操作本机文件或判断最终权限。保持 `internal/webui/static` 的嵌入式 ES 模块；不把迁移 `web/` 当成前置任务。

## 不可回退的行为

1. 用户数据只放在解析后的 `--data-dir`（未指定时见 `cmd/pi-tavern/main.go`），卡源只读，会话覆盖不反写原卡。无痕局不得污染正式库。
2. 固定模型、卡、预设、章节和能力集合下保持稳定前缀；时钟、状态和动态召回进入尾部。不得为接入 Pi 丢失技能目录、重复历史或强推每轮压缩。见 [回合语义](SESSION_LIFECYCLE.md)。
3. 老卡、预设、直连、桌面和 Web 路径都要保留。流式预览不反复重挂历史 iframe，不抢走上翻位置或编辑焦点。兼容失败须可见，禁止以放宽隔离换兼容。
4. 文件、环境、网络和外部工具权限由宿主和运行环境限制，不由角色提示词决定。见 [安全模型](SECURITY_MODEL.md)。
5. **Phase 1 只读工作区覆盖与 D03 边界**：可选的卡片工作区（`<data-dir>/cards/<cardId>/workspace/`）默认关闭（`legacy` 模式，零额外工具跳数），仅在显式切换为 `hybrid` 或 `workspace_first` 且目录有效时暴露只读工具（`workspace_list` / `workspace_read` / `workspace_search`），缺失时自动回退至 `card_lore`。Phase 1 工作区严格只读，**暂缓 Phase 2 代理磁盘写权限**；跨回合可变记忆与剧情状态唯一由 SQLite `memory_store` 事务管理，确保 Swipe、删楼、重生成与分支切换严格遵守 [决策 D03](DECISIONS.md)。

## 改动定位

| 问题 | 先读 | 约束 |
|---|---|---|
| 启动、模型来源、升级 | `cmd/pi-tavern/main.go`、`internal/pirpc/client.go`、`internal/agent/engine.go` | [运行时设计](RUNTIME_DESIGN.md) |
| RPC、工具及 SSE | `internal/agent/pi_rpc_runner.go`、`internal/pirpc/bridge_ext.go`、`internal/webui/server.go` | [适配契约](RUNTIME_CONTRACT.md) |
| 权限、扩展和卡片 | `internal/agent/tool_contract.go`、`internal/agent/preset_tool_bindings.go`、`internal/webui/static/sandbox-bridge.js` | [扩展模型](EXTENSION_MODEL.md) |
| 分支、归档和恢复 | `internal/store/`、`internal/agent/magic_context.go` | [回合语义](SESSION_LIFECYCLE.md) |

路线变更须按 [决策记录](DECISIONS.md) 处理；完成标准见 [验收](ACCEPTANCE.md)。
