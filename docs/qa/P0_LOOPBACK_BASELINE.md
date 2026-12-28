# P0｜回环基线（Loopback Baseline）验证说明与结果

关联任务：[LOOP_TASKS.md](../LOOP_TASKS.md)（P0｜把已有能力变成可复跑的基线） · [验收门禁](../ACCEPTANCE.md)（G0–G4）

## 1. 目标与边界

本交付为 **P0 回环基线**，仅包含测试、共用回环夹具与说明文档，**不修改任何生产代码行为**：

- **0 次外部模型请求，$0 费用**：全部流量绑定 `127.0.0.1` 本地回环，仅使用合成卡片、合成多楼层会话与假凭证（`p0-loopback-fake-<provider>-v1`）。
- **严格隔离**：独立临时 `--data-dir` 与 `data/pi/models.json`；不读取个人 Pi 配置、真实存档、原卡或任何密钥。
- **不降级直连**：未提供 Pi 运行时（`--runtime` 或 `--pi-bin`）时直接以退出码 `2` 失败关闭（`fail_closed_missing_runtime`），禁止静默回落到 Direct HTTP 后报通过。
- **原生能力保持原样**：隔离 `models.json` 仅替换 11 个原生 Provider 的 `baseUrl` 与假 `apiKey`，完整保留 Pi 1.3.0 原生 Provider、模型目录与协议适配器。

## 2. 交付组件与 P3 / P5 复用契约

| 文件 | 作用 |
|---|---|
| `scripts/fixtures/p0_loopback_upstream.py` | 共用回环上游接收端（`P0LoopbackUpstream`），覆盖 5 类 Pi API / 11 个原生 Provider；提供 `build_isolated_models_json()`、`TurnScenario` 故障注入，以及 `request_validator` / `custom_responder` 钩子供 P3（严格参数校验）与 P5（Gemini `thoughtSignature` / Chat `reasoning_content` & `reasoning_text`）直接复用。 |
| `scripts/test_p0_loopback_upstream.py` | 共用接收端的离线单元测试（无需 Pi 运行时），验证 5 API / 11 Provider 路由、SSE 编码、工具关联强校验（含 Gemini <3 无 ID 唯一配对）、断流、取消挂起、401 撤权及 P3 钩子。 |
| `scripts/test_p0_loopback_baseline.py` | P0 证据判定与资源清理的离线负向回归套件（19 项），覆盖 SQLite 连接显式关闭、缺工具追踪、第二包未选模型、线路/路径/关联错配、断流与上游 401 无收包 `transport_error`、半截提交、本地授权撤销后零发包，以及 `wrong_model` / `local_auth_revocation` 对不存在会话 HTTP 500、无关 500、无关 SSE error、错目标模型与非零退出的严格拒绝。 |
| `scripts/test-p0-loopback-baseline.py` | 端到端回环基线测试入口，驱动真实 `pi-tavern` 的 `GET /api/pi/models`、`POST /api/chat/stream` 与 SQLite（`pi-tavern.db`）回读（所有 SQLite/HTTP 句柄在成功与异常路径均显式关闭，不忽略临时目录清理异常），逐包核对 11 条原生线路（22 次回环请求、11 次独立宿主 `recall_history` 工具追踪与执行、11 次正文提交）与 7 类失败/隔离用例。 |

### 覆盖的 5 类 Pi API / 11 个原生 Provider

| Pi API | Provider ID | 回环基础路径 | 实际请求路径 |
|---|---|---|---|
| `openai-completions` | `deepseek`, `moonshotai`, `kimi-coding`, `zai`, `qwen-token-plan-cn` | `/<provider>/v1` | `/<provider>/v1/chat/completions` |
| `openai-responses` | `openai`, `xai` | `/<provider>/v1` | `/<provider>/v1/responses` |
| `anthropic-messages` | `anthropic`, `minimax` | `/anthropic`, `/minimax/anthropic` | `/anthropic/v1/messages`, `/minimax/anthropic/v1/messages` |
| `google-generative-ai` | `google` | `/google/v1beta` | `/google/v1beta/models/<model>:streamGenerateContent` |
| `mistral-conversations` | `mistral` | `/mistral` | `/mistral/v1/chat/completions` |

## 3. 可复跑命令

### 3.1 离线与 G0 基线门禁（无需 Pi 运行时）

```sh
CGO_ENABLED=0 go test -count=1 ./...
python3 scripts/check_http_api.py
python3 -m unittest scripts/test_p0_loopback_upstream.py scripts/test_p0_loopback_baseline.py -v
# 验证缺运行时时失败关闭（预期退出码 2，不降级直连）
python3 scripts/test-p0-loopback-baseline.py
```

### 3.2 Linux 独立锁定版本 Pi 1.3.0 协议端到端复跑

```sh
# 使用独立安装的锁定版本 @earendil-works/pi-coding-agent@1.3.0（例如通过指向 node + cli.js 的包装脚本）
python3 scripts/test-p0-loopback-baseline.py \
  --pi-bin /path/to/standalone-pi-1.3.0-wrapper \
  --report-json /tmp/p0-baseline-report.json
```

### 3.3 Windows 随包 Pi 1.3.0 端到端复验（本地主审执行）

```powershell
python scripts/test-p0-loopback-baseline.py `
  --binary .\dist\pi-tavern-p0.exe `
  --runtime .\dist\runtime\windows-x64\pi-1.3.0-node-22.21.0 `
  --report-json .\p0-windows-report.json
```

## 4. Linux 沙箱脱敏验证结果（基线 `fd8d4fa`，含 `a0a156b`）

### 运行时来源与差异说明

- **本机协议测试运行时**：Linux x86_64 沙箱中于仓库外临时目录独立安装的锁定版本 `@earendil-works/pi-coding-agent@1.3.0` + `Node v22.23.5`，通过 `--pi-bin`（`PI_TAVERN_PI_BIN`）与隔离 `PI_CODING_AGENT_DIR=<tmp>/data/pi` 启动。
- **与随包 Windows 运行时的差异**：未经过随包 `manifest.json` 完整性校验、Windows 发行树（`Node 22.21.0`）打包启动及 `bundled` 模式白名单环境裁剪（`--no-extensions` / `PI_TAVERN_PI_RUNTIME`）。因此下表将 **随包 Pi E2E** 与 **Windows 复验** 明确标记为 **`unverified`**，交由本地主审用同一提交的 Windows 随包构建复验。

### 4.1 总体通过 / 失败 / 未验表

| 检查项 | 状态 | 脱敏说明 |
|---|---|---|
| `CGO_ENABLED=0 go test -count=1 ./...` | **pass** | 全部 17 个 Go 包通过（含 `internal/pirpc`、`internal/agent`、`internal/webui` 既有严格视图与隔离回归） |
| `python3 scripts/check_http_api.py` | **pass** | 76/76 HTTP 路由合同与 Go 注册一致（P0 未修改公开 HTTP API） |
| `python3 -m unittest scripts/test_p0_loopback_upstream.py scripts/test_p0_loopback_baseline.py -v` | **pass** | 25/25 离线单元测试与负向回归通过（6 项接收端协议测试 + 19 项清理、证据破坏与错误归因负向回归） |
| 缺运行时失败关闭（无参数运行 `test-p0-loopback-baseline.py`） | **pass** | 返回退出码 `2`、`status: fail_closed_missing_runtime`，未降级 Direct HTTP |
| Linux 独立 Pi 1.3.0 协议 E2E（11 条线路） | **pass** | **11/11 线路、22/22 回环请求、11/11 独立宿主 `recall_history` 工具追踪与执行、11/11 SQLite 正文提交**；逐包线路、模型与 `authPresent` 全匹配；外部请求 `0` |
| Linux 独立 Pi 1.3.0 失败与隔离用例（7 项） | **pass** | `wrong_model`、`wrong_tool_correlation`、`stream_drop`、`cancel`、`upstream_auth_401`、`strict_view`、`local_auth_revocation` 全部通过（拒绝 `transport_error` 伪通过、证明接收端实收目标请求并触发故障、0 越权、0 旧线路回退、0 半截提交） |
| 随包 Pi E2E（`PI_TAVERN_PI_RUNTIME` + `manifest.json`） | **unverified** | Linux 沙箱无 Windows 随包发行树，未执行随包模式 E2E |
| Windows 平台复验（含桌面 WebView2 / 新建 Windows exe） | **unverified** | Linux 沙箱无 Windows 环境，待本地主审使用同一提交复验 |

### 4.2 11 条原生线路逐项记录（脱敏）

| Provider | Pi API | 选中模型 | 实际模型 | 请求数 | 工具关联 | 终态 | DB 回读 | 状态 |
|---|---|---|---|---:|---|---|---|---|
| `deepseek` | `openai-completions` | `deepseek/deepseek-flash` | `deepseek-flash` | 2 | `explicit_id` | `done` | committed | **pass** |
| `moonshotai` | `openai-completions` | `moonshotai/kimi-k2.6` | `kimi-k2.6` | 2 | `explicit_id` | `done` | committed | **pass** |
| `kimi-coding` | `openai-completions` | `kimi-coding/k3` | `k3` | 2 | `explicit_id` | `done` | committed | **pass** |
| `zai` | `openai-completions` | `zai/glm-4.7` | `glm-4.7` | 2 | `explicit_id` | `done` | committed | **pass** |
| `qwen-token-plan-cn` | `openai-completions` | `qwen-token-plan-cn/deepseek-v3.2` | `deepseek-v3.2` | 2 | `explicit_id` | `done` | committed | **pass** |
| `openai` | `openai-responses` | `openai/gpt-4.1-mini` | `gpt-4.1-mini` | 2 | `explicit_id` | `done` | committed | **pass** |
| `xai` | `openai-responses` | `xai/grok-4.3` | `grok-4.3` | 2 | `explicit_id` | `done` | committed | **pass** |
| `anthropic` | `anthropic-messages` | `anthropic/claude-sonnet-4-5` | `claude-sonnet-4-5` | 2 | `explicit_id` | `done` | committed | **pass** |
| `minimax` | `anthropic-messages` | `minimax/MiniMax-M2.7` | `MiniMax-M2.7` | 2 | `explicit_id` | `done` | committed | **pass** |
| `google` | `google-generative-ai` | `google/gemini-2.5-flash` | `gemini-2.5-flash` | 2 | `unique_name_pair` | `done` | committed | **pass** |
| `mistral` | `mistral-conversations` | `mistral/mistral-medium-2508` | `mistral-medium-2508` | 2 | `explicit_id` (9-char) | `done` | committed | **pass** |

### 4.3 7 项失败与隔离用例记录

| 用例 | 验证点 | 结果 |
|---|---|---|
| `wrong_model` | 有效会话（HTTP 200 SSE `user_turn` 匹配 `sessionId`）下请求不存在模型 `openai/nonexistent-p0-model-xyz` → SSE `error` 归因到目标模型与结构化 `model_not_found` 类别（拒绝不存在会话 HTTP 500、无关 500、无关 SSE error 与 `transport_error`），旧线路新增请求 `0`，DB 提交 `0`，最新楼层不变 | **pass** |
| `wrong_tool_correlation` | 接收端实收第 1 包 + 宿主观测到 `recall_history` 追踪 + 第 2 包工具关联不匹配返回 HTTP 400 → `error` 终态，未回退其他线路，DB 提交 `0` | **pass** |
| `stream_drop` | 接收端实收目标线路与模型请求、触发 `stream_drop` 并发送部分 delta（`partialDeltaEmitted: true`）后无终态断流 → 非传输类 `error` 终态，未回退其他线路，DB 提交 `0` 且无半截标记落库 | **pass** |
| `cancel` | 接收端实收目标线路与模型请求并触发 `hold_for_cancel`，收到部分 delta 后客户端中断请求 → 未回退其他线路，DB 提交 `0` 且无半截标记落库 | **pass** |
| `upstream_auth_401` | 接收端实收目标线路与模型请求并返回 HTTP 401（`auth_revoked_401`）→ 非传输类 `error` 终态，未回退其他线路，DB 提交 `0` 且无半截标记落库 | **pass** |
| `strict_view` | `--web` 模式携带 `strictView: true` 失败关闭返回 HTTP 403，新增上游请求 `0`、私密哨兵泄漏 `0`、DB 提交 `0`（桌面算子内嵌严格视角隔离同时由 `internal/pirpc` 与 `internal/webui` 的 `TestStrictView*` 回归覆盖） | **pass** |
| `local_auth_revocation` | 证明撤权前可用（目录存在且线路通过），从隔离 `models.json` 移除目标线路后重启 → 目标 Provider 从 `/api/pi/models` 消失，有效会话（HTTP 200 SSE `user_turn` 匹配 `sessionId`）发问返回指向目标模型的结构化 `model_not_found` / `provider_or_auth_unavailable` SSE `error`（拒绝不存在会话 500、无关 500、无关 SSE error 与 `transport_error`），**撤权后新增上游请求 `0`**，DB 提交 `0`，最新楼层不变 | **pass** |

## 5. 回退方式

本 PR 仅新增测试脚本、共用回环夹具与本文档，不触及任何生产代码、数据库结构或用户配置；回退只需直接 revert 本 PR 提交即可，零副作用。
