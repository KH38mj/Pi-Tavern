# P1 配置与凭证数据契约 v1（待评审，目标契约而非已实现 API）

> [任务总览](LOOP_TASKS.md) · [运行时契约](RUNTIME_CONTRACT.md) · [安全模型](SECURITY_MODEL.md) · [验收门禁](ACCEPTANCE.md) · [HTTP 合同](devtools/HTTP_API.md)

**文档状态**：契约评审草案（Docs/Spec-Only）。依据 [LOOP_TASKS.md](LOOP_TASKS.md) 要求，P1 必须先提交数据契约并通过评审（含信任边界与持久化独立复核），且完整实现需等待 P0 合并后再基于最新 `main` 接线。本文件明确区分**当前实现（基线 `fd8d4fa`，含 `a0a156b`）**与**P1 目标契约**，不声称已实现任何目标能力。

---

## 1. 现状基线与目标契约对照

### 1.1 当前实现（`main` @ `fd8d4fa` / 含 `a0a156b`）

| 模块与位置 | 当前实际行为（已存在代码） | P1 需解决的结构性缺口 |
|---|---|---|
| `internal/store/sqlite.go`（`app_settings` 表、`AppSettings`、`GetSettings`、`SaveSettings`） | 在 `app_settings(key='main')` 中以单一 JSON 存所有配置，将全局 RP 偏好（`userName`、`temperature`、`magicContextEnabled` 等）与唯一一套上游配置（`ProviderType`、`BaseURL`、`APIKey`、`DefaultModel`、`Models`、`ModelsSource`、`SummaryModel`、`ContextWindow`、`ContextRetry`）混存。 | 只能保存一套上游配置；无法并存“原生供应商 + 自定义中转”或“同地址双账号 / 同名模型双线路”；明文 `apiKey` 直接落在 `app_settings['main']` JSON 内。 |
| `internal/store/sqlite.go`（`NormalizeCredentialProtocol`、`CredentialScopeMatches`、`SameBudgetScope`） | `ProviderType` 仅区分 `"openai"` 与 `"gemini"`；`CredentialScopeMatches` 按 `(endpoint, protocol)` 二维判定保存/探活时的密钥复用；`SameBudgetScope` 按 `(model, endpoint, protocol, runtimeMode, runtimeSource, modelsSource)` 判定是否清空 `ContextWindow`/`ContextRetry`。 | 缺少稳定 `routeId` 维度：同地址双账号无法隔离；删除后同名重建缺少独立身份；`ProviderType` 将品牌与协议混为一谈，未知协议未被显式拒绝。 |
| `internal/webui/server.go`（`buildPiModelsJSON`、`inspectPiModelsConfig`、`syncManagedPiModels`、`pi-models-managed.json`） | 托管同步仅支持单提供商 key（默认 `"tavern"` 或按 `/` 拆分 `DefaultModel`）；`api` 仅判断 `strings.EqualFold(cfg.ProviderType, "gemini")` -> `"google-generative-ai"`，其余一律回落 `"openai-completions"`；将明文 `apiKey` 直接写入 `<data-dir>/pi/models.json`，并用 `pi-models-managed.json` 记录 SHA-256 区分 `missing`/`managed`/`manual`。 | 传入 `anthropic` 等非 Gemini 类型会静默走 `openai-completions`（`/chat/completions`）；按 `/` 拆分模型 ID 会误拆含斜杠的模型名；托管投影无法表达多条原生与自定义线路，也不支持独立撤权代次。 |
| `internal/agent/engine.go`（`resolveManagedPiModel`、`resolveRequestedModel`、`FetchModels`、直连发包） | 直连 `FetchModels` 与流式发包同样按 `strings.EqualFold(cfg.ProviderType, "gemini")` 二分，非 Gemini 一律走 OpenAI `/models` 或 `/chat/completions`（含 Responses 回退）；`resolveRequestedModel` 对内置占位 `gemini-4-carbon` 与 `ModelsSource=="upstream"` 做特殊映射。 | 无法按稳定线路 ID + 显式协议路由；同名模型无法区分原生线路还是自定义中转。 |
| `internal/pirpc/launch.go`、`internal/pirpc/runtime_fingerprint.go`、`internal/pirpc/worker.go` | `prepareChildEnv` 在随包模式下采用白名单环境，不继承个人密钥与 `NODE_OPTIONS`；`runtimeFingerprintForScope` 对 `models.json`、`provider-profiles.json`、`mcp.json` 等文件做内容哈希触发 worker 重建。 | 尚未纳入托管凭证/撤权版本号（如托管 `auth.json` 或投影版本）与主动退休通知，撤权时需确保旧进程池与缓存立刻失效。 |
| `internal/webui/operator.go`、`internal/webui/web_auth.go`、`internal/webui/catchup.go` | `DesktopOperator.Allows` 对桌面高敏接口强制 `X-PT-Operator` + 回环同源 + `Sec-Fetch-Site: same-origin`；`webAuth` 对非回环 `--web` 强制 Bearer/Cookie 鉴权；`catchupBook` 校验 `CatchupScope`（目前不含 `routeId`）。 | 当前 `POST /api/settings` 未与旧表单/非可信来源做线路与凭证写边界隔离；`CatchupScope` 需纳入稳定线路身份。 |

### 1.2 P1 目标契约原则

1. **单一真相源（Single Source of Truth）**：SQLite 为线路配置、当前选择与凭证引用的唯一持久化真相源；Pi 隔离目录内的托管配置文件（`<data-dir>/pi/models.json` 及托管凭证投影）仅是受控派生物，前端、模型目录（P2）和玩家界面（P4）只消费同一契约，不各自维护副本。
2. **四维身份严格分离**：明确区分**线路（`routeId`）**、**供应商品牌（`providerBrand` / `nativeProvider`）**、**实际协议（`api`）**与**模型 ID（`modelId`）**。
3. **默认拒绝与显式白名单**：未知协议拒绝，未验证字段拒绝，非可信写入入口拒绝，不可将内容或旧表单提升为配置/凭证权限。
4. **向后兼容与零意外外发**：旧 OpenAI/Gemini 单配置幂等迁移；空配置、独立直连模式与手工维护的非托管文件完整保留；迁移与读取均不产生任何外部网络请求。

---

## 2. 核心数据模型与身份分离

### 2.1 四维身份定义

| 概念 | 字段名 | 语义与不变量 |
|---|---|---|
| **稳定线路 ID** | `routeId` | 不透明、不可变随机标识（格式：`rt_<16-hex>`，迁移旧配置时使用确定性前缀如 `rt_legacy_v1`）。**永不**由显示名、URL、品牌或模型名推导；删除线路后即使使用完全相同的名称/URL/协议重建，也必须分配全新 `routeId`。 |
| **供应商品牌 / 原生 Provider** | `nativeProvider` / `providerBrand` | `kind == "native"` 时，`nativeProvider` 必填且对应 Pi 原生注册表中的 Provider ID（如 `openai`、`anthropic`、`google`、`deepseek`、`moonshotai`、`kimi-coding`、`zai`、`qwen-token-plan-cn`、`xai`、`minimax`、`mistral` 等；具体以运行时 Pi 目录为准，不硬编码死列表）。`kind == "custom"` 时，`nativeProvider` 必须为空，`providerBrand` 仅作可选展示标签，**严禁**用于推断请求协议或端点路径。 |
| **实际 API / 协议** | `api` | 规范化的协议枚举值，唯一决定出站线格式、能力映射（P3）与工具续轮路径。**严禁**按品牌名、URL 子串或“非 Gemini 一律 Chat”猜测协议。 |
| **模型 ID** | `modelId` | 线路内的不透明字符串（允许包含 `/` 等字符，如 `org/model` 或 `claude-sonnet-4-5`），**严禁**通过按 `/` 切分字符串来反推供应商或协议。运行时完整模型身份为二元组 `(routeId, modelId)`。 |

### 2.2 持久化存储模型（SQLite 目标 Schema）

在 `internal/store` 中新增独立事务表，与 `app_settings` 中的全局 RP 偏好解耦；敏感密钥独立存表，不混入普通设置 JSON。

#### A. `provider_routes`（线路元数据表，不含任何密钥明文）

```sql
CREATE TABLE IF NOT EXISTS provider_routes (
    id                   TEXT PRIMARY KEY,              -- routeId: "rt_<16-hex>"
    display_name         TEXT NOT NULL,                 -- 用户可见别名，1..64 字符，无控制字符
    kind                 TEXT NOT NULL,                 -- "native" | "custom"
    native_provider      TEXT NOT NULL DEFAULT '',      -- kind="native" 必填；kind="custom" 必须为空
    provider_brand       TEXT NOT NULL DEFAULT '',      -- 可选展示品牌，不参与协议分支
    api                  TEXT NOT NULL,                 -- 规范协议枚举（见 §3.3）
    base_url             TEXT NOT NULL DEFAULT '',      -- native 允许为空（沿用 Pi 默认端点）；custom 必填
    credential_ref       TEXT NOT NULL DEFAULT '',      -- 不透明引用 "cred_<16-hex>"，空表示未配置凭证
    default_model        TEXT NOT NULL DEFAULT '',      -- 该线路默认/首选 modelId（不透明字符串）
    model_overrides_json TEXT NOT NULL DEFAULT '{}',    -- 仅白名单结构化覆写与自定义模型清单（见 §3.2）
    compat_json          TEXT NOT NULL DEFAULT '{}',    -- 仅已验证兼容项白名单（见 §3.2）
    version              INTEGER NOT NULL DEFAULT 1,    -- 线路级乐观锁版本号（CAS）
    created_at           INTEGER NOT NULL,              -- Unix ms
    updated_at           INTEGER NOT NULL               -- Unix ms
);
```

#### B. `route_credentials`（凭证隔离表，严禁暴露给任何只读接口）

```sql
CREATE TABLE IF NOT EXISTS route_credentials (
    credential_ref     TEXT PRIMARY KEY,                -- 与 provider_routes.credential_ref 1:1 绑定
    route_id           TEXT NOT NULL UNIQUE,            -- 外键，一条线路至多一条有效凭证记录
    canonical_endpoint TEXT NOT NULL,                   -- NormalizeCredentialEndpoint(base_url)，native 默认端点记 "native:<native_provider>"
    canonical_api      TEXT NOT NULL,                   -- 规范协议枚举
    secret_value       TEXT NOT NULL,                   -- 密钥密文/原文仅存本表；不入日志、不入 app_settings、不回显
    credential_version INTEGER NOT NULL DEFAULT 1,      -- 每次写入/轮换/撤权单调递增
    revoked_at         INTEGER NOT NULL DEFAULT 0,      -- >0 表示已撤权时间戳；删除线路时物理删除行
    updated_at         INTEGER NOT NULL,
    FOREIGN KEY(route_id) REFERENCES provider_routes(id) ON DELETE CASCADE
);
```

> **约束说明**：
> - `credential_ref` 永不复用；撤权或轮换时，`credential_version` 递增且旧 `credential_ref` 失效或覆盖。
> - `route_credentials` 仅允许服务端可信发包层（直连引擎、`pirpc` 托管投影同步）按 `(route_id, canonical_endpoint, canonical_api)` 精确匹配读取；任何 `GET` HTTP 接口、审计表、SSE 事件、错误文案、卡片/预设上下文均不得读取 `secret_value`。

#### C. `route_selection`（当前选择与全局配置代次表，单行 `id = 1`）

```sql
CREATE TABLE IF NOT EXISTS route_selection (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    active_route_id  TEXT NOT NULL DEFAULT '',          -- 当前激活线路 routeId（空表示未选定）
    active_model_id  TEXT NOT NULL DEFAULT '',          -- 当前激活模型 modelId（不透明）
    summary_route_id TEXT NOT NULL DEFAULT '',          -- 摘要专用线路（空表示跟随 active_route_id）
    summary_model_id TEXT NOT NULL DEFAULT '',          -- 摘要专用模型（空表示跟随 active_model_id）
    config_version   INTEGER NOT NULL DEFAULT 1,        -- 全局配置代次，每次线路/选择/凭证变更单调递增
    schema_version   INTEGER NOT NULL DEFAULT 1,        -- 迁移版本号
    updated_at       INTEGER NOT NULL
);
```

### 2.3 对外公开 DTO（无密钥视图）

所有读接口返回的线路对象均采用脱敏只读视图，**绝对不包含 `apiKey` 或 `secret_value`**：

```json
{
  "configVersion": 7,
  "schemaVersion": 1,
  "activeSelection": {
    "routeId": "rt_a1b2c3d4e5f60708",
    "modelId": "claude-sonnet-4-5",
    "summaryRouteId": "",
    "summaryModelId": ""
  },
  "routes": [
    {
      "routeId": "rt_a1b2c3d4e5f60708",
      "displayName": "官方 Anthropic",
      "kind": "native",
      "nativeProvider": "anthropic",
      "providerBrand": "anthropic",
      "api": "anthropic-messages",
      "baseUrl": "",
      "credentialRef": "cred_9988776655443322",
      "credentialStatus": "configured",
      "credentialVersion": 2,
      "defaultModel": "claude-sonnet-4-5",
      "modelOverrides": {},
      "compat": {},
      "version": 3,
      "createdAt": 1766900000000,
      "updatedAt": 1766900500000
    }
  ]
}
```

其中 `credentialStatus` 仅允许三个枚举值：`"missing"`（未配置）、`"configured"`（已配置且 `revoked_at == 0`）、`"revoked"`（已显式撤权）。

### 2.4 旧字段映射表（ grounded in `internal/store/sqlite.go` & `internal/webui/server.go` ）

| 现有字段 / 文件 | 现有代码位置 | P1 归属与映射规则 |
|---|---|---|
| `AppSettings.ProviderType` (`"openai"` / `"gemini"`) | `internal/store/sqlite.go:739`、`internal/webui/server.go:140` | 迁移映射为 `kind: "custom"` + `api`: `"openai"` → `"openai-completions"`，`"gemini"` → `"google-generative-ai"`。P1 新接口与旧接口均**拒绝未知值**，不再静默回落 `"openai-completions"`。 |
| `AppSettings.BaseURL` | `internal/store/sqlite.go:740` | 映射为迁移线路的 `base_url`；凭证隔离域通过 `NormalizeCredentialEndpoint(base_url)` 规范化。 |
| `AppSettings.APIKey` / `HasAPIKey` | `internal/store/sqlite.go:741-742` | 迁入 `route_credentials.secret_value` 并生成 `credential_ref`；公开 DTO 仅返回 `credentialStatus`、`credentialVersion`（旧 `GET /api/settings` 兼容视图继续保持 `apiKey: ""` 与布尔 `hasApiKey`）。**严禁**将新线路或另一账号的密钥回写到 `app_settings['main'].apiKey`。 |
| `AppSettings.DefaultModel` | `internal/store/sqlite.go:743` | 映射为 `route_selection.active_model_id` 与迁移线路的 `default_model`。工厂占位符 `"gemini-4-carbon"` 在未配置真实端点/密钥时不触发假迁移。 |
| `AppSettings.Models` | `internal/store/sqlite.go:744` | 映射为迁移线路 `model_overrides_json.models` 中的结构化自定义模型条目（`id` 保持原样，不自动注入未确认能力）。 |
| `AppSettings.ModelsSource` (`"upstream"` / `""`) | `internal/store/sqlite.go:745`、`internal/agent/engine.go:199` | 由线路 `kind` 与不透明 `modelId` 契约取代：所有 `modelId` 均视为不透明字符串，不再按 `/` 猜测前缀；Pi 托管投影为每条自定义线路分配独立 provider key（如 `pt-rt-<routeId>`），不再共用 `"tavern"`。 |
| `AppSettings.SummaryModel` | `internal/store/sqlite.go:760` | 映射为 `route_selection.summary_model_id`（`summary_route_id` 默认为空即跟随主线路）。 |
| `AppSettings.ContextWindow` / `ContextRetry` | `internal/store/sqlite.go:761-762, 775-792` | 保留语义，但 `SameBudgetScope` 升级为绑定 `(routeId, modelId, canonicalEndpoint, canonicalApi, runtimeMode, runtimeSource)`；切换线路或模型必然清零。 |
| `AppSettings.RuntimeMode` / `RuntimeSource` / `RuntimePolicyVersion` / `ThinkingLevel` / RP 偏好字段 | `internal/store/sqlite.go:736-738, 746-759` | 继续作为全局偏好留在 `app_settings['main']`，不与单条线路强耦合。 |
| `<data-dir>/pi/models.json` & `pi-models-managed.json` | `internal/webui/server.go:98-277` | 保留 `missing` / `managed` / `manual` 分类机制与 SHA-256 校验；`pi-models-managed.json` 升级至 `version: 2`，同时记录 `configVersion`、`modelsSha256` 与托管凭证投影摘要，确保手工文件永不被覆盖。 |

---

## 3. 原生路线 vs. 自定义路线：能力边界与协议安全

### 3.1 原生路线（`kind: "native"`）

- **能力与目录复用**：优先直接沿用随包/隔离 Pi 的原生模型目录（P2 经 `get_available_models` 获取）及其默认能力（上下文窗口、最大输出、图像输入、思考/推理能力、默认端点）。酒馆不在 Go 代码中维护第二套 42 供应商 / 1,614 模型的硬编码表。
- **允许配置字段**：
  - `displayName`（必填，用户别名，允许同供应商创建多条不同账号线路）
  - `nativeProvider`（必填，Pi 原生 Provider ID）
  - `api`（默认取 Pi 原生目录协议；仅允许白名单内协议）
  - `baseUrl`（可选；留空表示使用 Pi 原生默认端点；非空时必须通过 `validateOutboundURL` SSRF 校验）
  - `defaultModel`（可选，默认模型 ID）
  - `modelOverrides`（可选，仅允许对目录内模型的白名单覆写，如显式 `contextWindow` 上限或已验证 `compat` 项，不得注入任意脚本/命令字段）
- **同供应商多账号与同名模型**：在 Pi 托管投影中，若用户为同一 `nativeProvider` 创建多条线路（例如“官方账号 A”与“官方账号 B”），P1 必须为不同 `routeId` 提供隔离的投影键与凭证绑定（不互相覆盖同一 provider 槽位），由 P2 按 `(routeId, modelId)` 精确选中并在本轮结束后核对实际模型与协议。

### 3.2 自定义路线（`kind: "custom"`）白名单结构化字段

自定义路线只接受**严格 JSON 解析**（参考 `internal/store/palettes.go`：拒绝未知字段、重复键、BOM、非 UTF-8、超长载荷），允许字段严格限定为以下白名单：

| 层级 | 字段名 | 类型与校验约束 |
|---|---|---|
| 线路级 | `displayName` | `string`，必填，去空白后 1..64 字符，禁止控制字符 |
| 线路级 | `baseUrl` | `string`，必填，仅 `http`/`https`，禁止 opaque URL 与嵌入 userinfo，必须通过 `internal/agent/outbound.go` SSRF 策略（非回环默认阻断回环/私网/链路本地） |
| 线路级 | `api` | `string`，必填，必须在协议白名单内（见 §3.3） |
| 线路级 | `defaultModel` | `string`，可选，若非空必须对应 `models` 中已声明或合法不透明模型 ID |
| 线路级 | `models` | `array<CustomModelSpec>`，必填（允许空数组但未声明模型时不可作为自定义目标发包），上限（例如 ≤ 256 条） |
| 模型级 (`CustomModelSpec`) | `id` | `string`，必填，1..256 字符，不透明字符串（不拆 `/`） |
| 模型级 | `name` | `string`，可选，1..128 字符，缺省同 `id` |
| 模型级 | `contextWindow` | `integer`，可选，`0`（未知）或 `1024..10000000`（对齐 `internal/store/sqlite.go:767-773`） |
| 模型级 | `maxOutput` | `integer`，可选，`0`（未知）或 `1..1000000` |
| 模型级 | `vision` | `boolean`，可选，默认 `false`（显式声明图像输入能力；映射到 Pi `input: ["text", "image"]` 或 `["text"]`） |
| 模型级 | `thinking` | `boolean`，可选，默认 `false`（显式声明思考/推理能力；映射到 Pi `reasoning` 字段） |
| 模型级 / 线路级 | `compat` | `object`，可选，**仅允许已验证的兼容开关白名单**（见下） |

**`compat` 已验证兼容项白名单（暂定初版，按 P0/P3 实测增补）**：
- `supportsDeveloperRole` (`bool`)
- `supportsReasoningEffort` (`bool`)
- `supportsStore` (`bool`)
- `maxTokensField` (`"max_tokens"` | `"max_completion_tokens"`)
- `requiresToolResultName` (`bool`)
- `requiresThinkingAsText` (`bool`)

任何未在白名单中的 `compat` 键（例如任意 HTTP `headers` 注入、自定义模板、代理/脚本字段）一律返回 `400 invalid_shape` 拒绝。

### 3.3 协议白名单与未知协议拒绝规则

| 规范协议 (`api`) | Pi RPC 支持 | 直连（Direct）支持 | 说明 |
|---|---|---|---|
| `openai-completions` | 是 | 是 | OpenAI Chat Completions (`/chat/completions`) |
| `openai-responses` | 是 | 是 | OpenAI Responses (`/responses`) |
| `google-generative-ai` | 是 | 是 | Gemini Native (`/v1beta/models/...`) |
| `anthropic-messages` | 是 | **否（拒绝）** | P7 暂缓直连新增 Messages；在 Direct 模式下必须显式返回协议不支持错误，**严禁**静默走 `/chat/completions` |
| `mistral-conversations` | 是 | **否（拒绝）** | 仅随包/隔离 Pi RPC 支持；Direct 模式下显式拒绝 |
| 其他任意字符串（如 `"anthropic"`、`"claude"`、`"custom"`、拼写错误） | **拒绝** | **拒绝** | 在保存、探活、切换、发包四个阶段均直接拒绝（HTTP `400 unsupported_protocol`），**严禁**回落到 `openai-completions` 或 `/chat/completions` |

> **关键修复点**：当前 `internal/webui/server.go:139-144` 与 `internal/agent/engine.go:1296, 1623` 使用 `if gemini ... else openai` 的二分逻辑，会导致 `"anthropic"` 被静默当成 OpenAI `/chat/completions` 发送。P1 契约强制改为**显式协议白名单查表**，彻底消除静默协议错配。

### 3.4 明确禁止项（安全硬红线）

1. **禁止网页任意写入 `models.json` / `auth.json`**：不提供任何原始 JSON 上传、原始文件编辑或路径指定接口；`<data-dir>/pi/models.json` 及托管认证文件只能由服务端根据已校验的结构化白名单单向生成。
2. **禁止凭证命令执行**：Pi 生态部分配置语法支持以 `!` 开头的命令执行获取密钥（例如 `!security find-generic-password ...`）。P1 强制要求凭证写入校验**拒绝**命令前缀/非字面量密钥语法，且托管投影永不生成任何可执行命令项，仅传递字面量凭证（或经宿主内存/隔离安全通道注入）。
3. **禁止环境变量展开**：自定义路线的 `baseUrl`、`api`、`models` 及凭证字段中出现的 `$VAR`、`${VAR}` 或与宿主环境变量同名的字符串，**严禁**在宿主 Go 层或 Pi 子进程层展开为宿主环境变量值。随包 Pi 沿用 `internal/pirpc/launch.go` 的 `prepareChildEnv` 白名单环境（不继承宿主个人 API Key 环境变量）；同时托管投影必须避免将用户输入的普通字符串误识别为 Pi 环境变量名读取。

---

## 4. 凭证安全、隔离与信任边界

### 4.1 可信写入入口与只读脱敏原则

| 操作类型 | 桌面模式（Desktop） | 本地回环 `--web`（`127.0.0.1`/`::1`/`localhost`） | 非回环 `--web` / LAN 访客 | 卡片 / iframe / 预设 / 模型工具 / 旧表单 |
|---|---|---|---|---|
| 读取线路列表与凭证状态 (`GET /api/routes`) | 允许（不含密钥） | 允许（不含密钥） | 需有效 Web 鉴权；LAN 访客只读且不含密钥与敏感路径 | **拒绝**（跨域/沙箱阻断） |
| 创建/修改/删除线路、切换激活线路 | 仅顶层可信窗口（`DesktopOperator.Allows(r)` 校验 `X-PT-Operator` + 精确回环 `Origin` + `Sec-Fetch-Site: same-origin`） | 仅本机回环同源操作者（非跨域、非卡片 iframe） | **拒绝**（LAN 访客不可改线路；仅当未来显式引入管理员凭证另议，P1 默认拒绝 LAN 写线路） | **严格拒绝**（`403 denied`） |
| 写入 / 轮换 / 撤销凭证 (`POST /api/routes/credentials`) | 仅顶层可信窗口（`DesktopOperator.Allows(r)`） | 仅本机回环同源操作者 | **严格拒绝**（`403 denied`） | **严格拒绝**（`403 denied`） |
| 读取密钥明文 | **无此接口（永不提供）** | **无此接口（永不提供）** | **无此接口（永不提供）** | **无此接口（永不提供）** |

- **旧表单隔离**：现有 `POST /api/settings` 仅保留全局 RP 偏好与单配置兼容过渡；一旦存在多线路配置或来自不可信上下文，旧表单提交**不得**改写其他线路、不得清空/覆盖其他线路的凭证、也不得借用已存凭证探测新地址。
- **零秘密回显**：所有 `GET` 响应、SSE 流、`POST /api/routes/probe` 错误文案（沿用 `sanitizeProbeError`）、`turn_audit`、日志与诊断导出均不得包含 `secret_value`、密钥前后缀、`?key=` 查询参数或原始认证头。

### 4.2 三维隔离矩阵（线路 × 端点 × 协议）

每条凭证由 `(routeId, canonicalEndpoint, canonicalApi)` 三元组严格限定作用域。以下四种高危场景必须在 P1 实施时提供独立负向回归测试：

| 场景 | 预期行为与硬性不变量 |
|---|---|
| **1. 同地址不同账号** | 线路 A 与线路 B 均指向 `https://relay.example/v1` + `openai-completions`，分别保存 Key A 与 Key B。两者拥有独立 `routeId`、`credentialRef` 与 Pi 投影 key（`pt-rt-<routeIdA>` vs `pt-rt-<routeIdB>`）；选中 A 时发包必带 Key A，选中 B 时必带 Key B，绝不串用。 |
| **2. 同名模型跨线路** | 线路 A（原生 `anthropic`，模型 `claude-sonnet-4-5`）与线路 B（自定义中转，模型 `claude-sonnet-4-5`）并存。选择与发包绑定 `(routeId, modelId)`，不以裸 `modelId` 查找凭证或端点；切换后本轮实际端点、协议与账号别名立即对应新线路。 |
| **3. 修改端点（URL）或协议** | 编辑线路 A，将 `baseUrl` 从 `https://a.example/v1` 改为 `https://b.example/v1`（或修改 `api`），且未在本次请求显式提供新密钥：系统**必须**解绑并清除旧 `credentialRef`（状态变为 `missing`），**严禁**静默保留旧 Key 发往新地址/新协议。 |
| **4. 删除后同名重建** | 删除线路 A（含物理删除其 `route_credentials` 行并递增 `configVersion`），随后以完全相同的 `displayName`、`baseUrl`、`api`、`defaultModel` 新建线路 A'：新线路分配新 `routeId`，`credentialStatus` 为 `missing`，**严禁**借用或复活已删除线路的旧 Key。 |

### 4.3 预算不继承与跨进程/缓存立即撤权

1. **切换目标不继承预算**：
   - `store.SameBudgetScope` 升级为比较 `(routeId, modelId, canonicalEndpoint, canonicalApi, runtimeMode, runtimeSource)`。
   - 任何线路切换、模型切换、端点变更或协议变更（即使同一次请求中携带 `contextWindow`/`contextRetry`）都必须清零 `contextWindow = 0`、`contextRetry = false`。
   - `agent.CatchupScope`（`internal/agent/catchup.go:51`）必须纳入 `routeId`、`api` 与 `credentialVersion`（或 `routeVersion`）；线路/凭证变化时，`catchupBook` 中既有授权立即失效并触发 `RevokeCatchupGrant`，已发生的扣费保留不退回。
2. **撤权阻断后续请求（跨旧进程与缓存）**：
   - **原子状态更新**：`POST /api/routes/credentials` 执行 `action: "revoke"`（或删除线路）时，在同一 SQLite 事务内更新 `route_credentials.revoked_at`、清空 `secret_value`、递增 `credential_version` 与 `route_selection.config_version`，并原子重写托管 Pi 投影文件（写入临时文件 + `fsync` + 原子重命名，不覆盖 `manual` 文件）。
   - **本进程缓存与 Pi Worker 池立刻失效**：
     - `runtimeFingerprintForScope`（`internal/pirpc/runtime_fingerprint.go`）必须纳入托管 `models.json` 与托管凭证投影（如 `auth.json` / `pi-models-managed.json`）的字节内容哈希。
     - 撤权/删除线路后，宿主立即通知 `pirpc.Client` 退休并销毁全部空闲 worker，对正在运行中的 worker 标记 `retireAfterTurn`（若在工具续轮下一包前发现撤权则直接中止回合，匹配现有 `checkTurnApproval` 语义）。
   - **跨旧进程阻断**：若存在持有同一 `--data-dir` 的另一旧酒馆进程或缓存快照，每次出站请求前（直连引擎发包前 & Pi 桥 `before_provider_request` / 回合启动前）必须直接回读 SQLite `route_credentials` 校验 `credential_ref` 存在、`revoked_at == 0` 且 `(canonical_endpoint, canonical_api)` 与本次目标完全匹配；不匹配或已撤权则立即在发包前拒绝，旧进程与缓存**不得**恢复授权。

---

## 5. 幂等旧配置迁移与回退策略

### 5.1 迁移输入分类与处理规则

迁移在 `Store.Open`（或显式初始化阶段）内通过单个 SQLite `IMMEDIATE` 事务执行，以 `route_selection.schema_version` 与迁移标记保证幂等：

| 旧库场景 | 识别条件 | 迁移结果（确定性、幂等） |
|---|---|---|
| **1. 全新空库 / 未改动的工厂默认** | `app_settings['main']` 不存在，或仅含工厂默认占位（`BaseURL == "http://127.0.0.1:8790/v1"`、`APIKey == ""`、`DefaultModel == "gemini-4-carbon"`、`ModelsSource == ""`） | 初始化 `route_selection(schema_version=1, active_route_id='', active_model_id='')`，**不**创建虚假线路或假凭证，**不**发起任何联网请求。 |
| **2. 旧 OpenAI / Gemini 单配置** | `app_settings['main']` 含用户配置的有效 `BaseURL` 或 `APIKey` 或非占位 `DefaultModel`，且 `ProviderType` 为 `""`/`"openai"`/`"gemini"` | 在 `provider_routes` 中以确定性 ID（如 `rt_legacy_v1`）创建 1 条 `kind="custom"` 线路；`api` 按映射规则转为 `"openai-completions"` 或 `"google-generative-ai"`；`APIKey`（若非空）迁入 `route_credentials` 并绑定 `(rt_legacy_v1, canonicalEndpoint, api)`；`route_selection` 指向 `(rt_legacy_v1, DefaultModel)`（及 `SummaryModel`）；保留 `Models` 清单。 |
| **3. 独立直连模式** | `RuntimeMode == "direct"` | 完整保留 `RuntimeMode == "direct"`；**不**创建或修改 `<data-dir>/pi/` 下的任何文件，**不**要求随包或外部 Pi 存在。 |
| **4. 非托管 / 手工 Pi 配置** | `<data-dir>/pi/models.json` 被 `inspectPiModelsConfig` 判定为 `"manual"`，或用户处于显式外部个人 Pi 模式 | **严禁**覆盖、删除或向该文件注入凭证；保留原文件并在设置/线路接口返回 `piModelsConfig: "manual"` 提示。 |
| **5. 重复执行迁移（升级两次）** | `route_selection.schema_version >= 1`（或 `rt_legacy_v1` 已存在） | 空操作（no-op），不重复插入线路、不覆盖用户升级后新建/编辑的线路、不重置 `config_version`。 |

### 5.2 回退兼容与防密钥泄漏红线

- **旧版回退兼容**：旧版二进制只读 `app_settings['main']`，不感知 `provider_routes`/`route_credentials` 新表。迁移时**保留** `app_settings['main']` 中非线路偏好字段，且：
  - 升级后用户若新增了**其他账号/其他线路**，**严禁**将新账号的 `secret_value` 投影或回写到 `app_settings['main'].apiKey`（防止回退旧版后把账号 B 的密钥错发给旧版配置的地址）。
  - 旧版回退后只读或重升到新版时，已存在的 `provider_routes`/`route_selection` 保持完整一致，不重复迁移。
- **写入中断恢复**：SQLite 迁移在同一事务内原子提交（中途崩溃自动回滚，不留半份迁移状态）；托管 Pi 配置文件采用“先写临时文件 → 刷盘 → 原子重命名 → 更新 `pi-models-managed.json`”流程，避免半截 JSON 破坏 Pi 启动。

### 5.3 迁移故障必测矩阵（P1 实施 PR 验收项）

使用合成旧库（0 真实密钥、0 外网请求）逐项覆盖：
1. **升级两次**：连续两次打开/运行迁移，验证表行数、`routeId`、`activeSelection`、`credentialRef` 完全一致。
2. **写入中断**：在迁移事务提交前或托管文件重命名前注入失败，重启后重新打开，验证不留半份状态且可恢复完成。
3. **重启一致性**：迁移并新增第二条线路后重启进程，验证两条线路与选择状态、凭证状态完整保留。
4. **回退旧版再重升**：模拟旧版二进制打开升级后的库（读取 `app_settings['main']`），验证旧版不会读到新账号的密钥；再用新版重开，验证不重复迁移且多线路完好。
5. **手工文件与空配置保护**：分别对 `manual` `models.json`、空配置、独立 `direct` 模式跑迁移，验证文件字节哈希不变、外网请求为 0。

---

## 6. HTTP API 同步计划（`HTTP_API.md` / `http-api.json` / `test_http_api.py`）

> **本 PR 约束**：当前 PR 仅交付契约文档，**不修改** `internal/webui/server.go`、`docs/devtools/http-api.json`、`docs/devtools/HTTP_API.md` 与 `scripts/test_http_api.py`，以保证当前代码树上的 `python3 scripts/check_http_api.py`（76/76 路由）与 `scripts/test_http_api.py`（15/15 单测）持续全绿。以下为**即将到来的 P1 实施 PR** 的精确接口同步清单。

### 6.1 计划新增路由（均归入 `group: "Pi 与设置"`）

| 计划路由 | `mutating` | 信任边界 | 请求关键参数 | 成功响应 `success.fields`（无密钥） | 关键错误码 |
|---|---|---|---|---|---|
| `GET /api/routes` | `false` | 常规读取（非回环 `--web` 需 Web 鉴权） | 无 | `configVersion`, `schemaVersion`, `activeSelection`, `routes`, `piModelsConfig`, `piModelsNotice` | `500 routes_unavailable` |
| `POST /api/routes` | `true` | 可信写入入口（桌面 `X-PT-Operator` / 本机回环；LAN 访客 `403 denied`） | `configVersion`（CAS）、`displayName`、`kind`、`nativeProvider`、`providerBrand`、`api`、`baseUrl`、`defaultModel`、`models`、`compat`、可选初始 `apiKey` | `configVersion`, `route`, `piModelsConfig`, `piModelsUpdated`, `piModelsNotice` | `400 invalid_shape`、`400 unsupported_protocol`、`400 invalid_outbound_url`、`403 denied`、`409 revision_conflict` |
| `PUT /api/routes` | `true` | 同上 | `routeId`、`version`（线路 CAS）、允许修改的白名单字段（不含密钥；变更 `baseUrl`/`api` 自动解绑旧凭证） | `configVersion`, `route`, `credentialDetached`, `budgetCleared`, `piModelsConfig`, `piModelsUpdated`, `piModelsNotice` | `400 invalid_shape`、`400 unsupported_protocol`、`403 denied`、`404 route_not_found`、`409 revision_conflict` |
| `DELETE /api/routes` | `true` | 同上 | `routeId`、`version`（query 或 body） | `ok`, `configVersion`, `activeSelection`, `piModelsConfig`, `piModelsUpdated` | `400 invalid_shape`、`403 denied`、`404 route_not_found`、`409 revision_conflict` |
| `POST /api/routes/select` | `true` | 同上 | `configVersion`、`routeId`、`modelId`、可选 `summaryRouteId`、`summaryModelId` | `configVersion`, `activeSelection`, `budgetCleared`, `catchupRevoked` | `400 invalid_shape`、`400 unsupported_protocol`、`403 denied`、`404 route_not_found`、`409 revision_conflict` |
| `POST /api/routes/credentials` | `true` | **仅可信写入入口**（桌面 `X-PT-Operator` / 本机回环；LAN 访客/卡片/预设 `403 denied`） | `routeId`、`version`、`action`（`"set"` \| `"revoke"`）、`apiKey`（仅 `action=="set"` 必填，拒绝 `!cmd` 与环境变量语法） | `ok`, `configVersion`, `routeId`, `credentialRef`, `credentialStatus`, `credentialVersion`, `piModelsUpdated` | `400 invalid_shape`、`400 invalid_credential_syntax`、`403 denied`、`404 route_not_found`、`409 revision_conflict` |
| `POST /api/routes/probe` | `false` | 常规探活（不修改设置，受 SSRF 与三维凭证域保护） | `routeId`（可选，按已存线路探活）或草稿 `api` + `baseUrl` + 可选 `apiKey`（地址/协议变更绝不复用旧 Key） | `models`, `api`, `routeId` | `400 invalid_shape`、`400 unsupported_protocol`、`400 invalid_outbound_url`、`404 route_not_found`、`502 upstream_probe_failed`（脱敏） |

### 6.2 现有路由同步变更计划

1. `GET /api/settings`：继续返回无密钥的全局设置，补充当前激活线路只读摘要与 `configVersion`，保持既有字段兼容。
2. `POST /api/settings`：明确收窄为全局 RP/运行时偏好更新；若请求体携带旧线路字段，受可信入口与旧表单隔离边界约束（禁止借旧表单改写多线路凭证或窃取另一线路密钥）。
3. `POST /api/settings/models`：收紧协议校验，拒绝未知 `providerType`（不再默认按 OpenAI `/models` 发包）；保留三维凭证域不复用规则。
4. `GET /api/pi/models`：为 P2 预留字段对齐（每条模型可携带 `routeId`、`api`、`credentialStatus`，区分目录可见与凭证已配）。

### 6.3 P1 实施 PR 的 `check_http_api.py` 与 `test_http_api.py` 同步步骤

在 P1 实施 PR 中，必须同步完成以下 5 步并通过全部校验：
1. 在 `internal/webui/server.go` 中以 `"METHOD /path"` 格式注册全部新增业务路由（不引入额外静态兜底路由）。
2. 在 `docs/devtools/http-api.json` 中逐条登记新增路由的完整 schema（`method`、`path`、`group`、`summary`、`mutating`、`params`、`success`、`errors`、`sideEffects`），并更新现有受影响路由的参数/错误/副作用说明。
3. 在 `docs/devtools/HTTP_API.md` 的 `### Pi 与设置` 表格中补齐全部 `` `METHOD /path` `` 条目与信任边界说明（特别是 `X-PT-Operator` / LAN 拒绝与零密钥回显）。
4. 在 `scripts/test_http_api.py` 中：
   - 更新 `test_real_spec_and_doc_pass` 的路由总数断言（当前基线为 `76` → 按实际新增数量精确更新）；
   - 新增 `test_routes_and_credentials_contract` 契约单测，断言：
     - 读接口 `success.fields` 不得包含 `apiKey`/`secret`；
     - 写凭证接口登记了 `403 denied`、`400 unsupported_protocol` / `400 invalid_credential_syntax` 与 `409 revision_conflict`；
     - `HTTP_API.md` 包含关键安全约束标记。
5. 运行验证命令并附结果：
   - `python3 scripts/check_http_api.py`
   - `python3 -m unittest discover -s scripts -p test_http_api.py`
   - `CGO_ENABLED=0 go test -count=1 ./...`

---

## 7. 评审与实施前检查清单（待维护者签收）

在进入 P1 代码实施前（且 P0 合并后），需确认以下评审项：

- [ ] **身份与模型**：确认 `routeId` / `nativeProvider` / `api` / `modelId` 四维分离及 SQLite 三表（`provider_routes`、`route_credentials`、`route_selection`）结构无遗漏。
- [ ] **Pi 投影方案**：确认同供应商多账号在托管 `<data-dir>/pi/models.json` 与托管凭证文件中的投影键规则，以及与随包 Pi 1.3.0 的兼容性（不触发 `!cmd` 与环境变量展开，不覆盖 `manual` 文件）。
- [ ] **信任边界独立复核**：确认桌面 `DesktopOperator`、本地回环 `--web`、非回环 LAN 访客与旧 `POST /api/settings` 表单的读写权限矩阵。
- [ ] **撤权与预算联动**：确认 `SameBudgetScope`、`CatchupScope`、`runtimeFingerprintForScope` 及跨进程出站前凭证复核路径满足 G2/G3 要求。
- [ ] **迁移与回退**：确认旧 OpenAI/Gemini 单配置迁移、空配置、独立 Direct 模式与回退旧版不投影其他账号密钥的边界。
