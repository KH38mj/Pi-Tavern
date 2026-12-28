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

### 2.2 持久化存储模型（SQLite 目标 Schema 与数据库级强约束）

在 `internal/store` 中新增独立事务表，与 `app_settings` 中的全局 RP 偏好解耦；敏感密钥独立存表，不混入普通设置 JSON。

> **连接与事务前提**：`Store.Open` 必须在连接池的**每一条** SQLite 连接上显式启用 `PRAGMA foreign_keys = ON;`（例如通过连接 DSN 或 `ConnectHook`），且所有线路/凭证/选择变更均在单次 `BEGIN IMMEDIATE ... COMMIT` 事务内完成。

#### A. `provider_routes`（线路元数据表，不含任何密钥明文）

```sql
CREATE TABLE IF NOT EXISTS provider_routes (
    id                   TEXT PRIMARY KEY CHECK (length(id) > 0),  -- routeId: "rt_<16-hex>" 或 "rt_legacy_v1"
    display_name         TEXT NOT NULL CHECK (length(trim(display_name)) BETWEEN 1 AND 64),
    kind                 TEXT NOT NULL CHECK (kind IN ('native', 'custom')),
    native_provider      TEXT NOT NULL DEFAULT '',                 -- kind='native' 必填；kind='custom' 必须为空
    provider_brand       TEXT NOT NULL DEFAULT '',                 -- 可选展示品牌，不参与协议分支
    api                  TEXT NOT NULL CHECK (api IN (
                             'openai-completions',
                             'openai-responses',
                             'google-generative-ai',
                             'anthropic-messages',
                             'mistral-conversations'
                         )),
    base_url             TEXT NOT NULL DEFAULT '',                 -- native 允许为空；custom 必填
    credential_ref       TEXT UNIQUE DEFAULT NULL                  -- NULL 表示未配置凭证（对外 DTO 序列化为 ""）
                         CHECK (credential_ref IS NULL OR credential_ref LIKE 'cred_%'),
    default_model        TEXT NOT NULL DEFAULT '',                 -- 该线路默认/首选 modelId（不透明字符串）
    model_overrides_json TEXT NOT NULL DEFAULT '{}',               -- 仅白名单结构化覆写与自定义模型清单（见 §3.2）
    compat_json          TEXT NOT NULL DEFAULT '{}',               -- 仅已验证兼容项白名单（见 §3.2）
    version              INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1), -- 线路级乐观锁版本号（CAS）
    created_at           INTEGER NOT NULL,                         -- Unix ms
    updated_at           INTEGER NOT NULL,                         -- Unix ms
    CHECK ((kind = 'native' AND length(native_provider) > 0)
        OR (kind = 'custom' AND native_provider = '' AND length(base_url) > 0)),
    -- 复合外键：当 credential_ref 非 NULL 时，必须精确匹配同一条 route_id 在 route_credentials 中的行；
    -- 从而在数据库层彻底阻断“线路 A 的 credential_ref 指向线路 B 的凭证”或悬空引用。
    FOREIGN KEY (id, credential_ref)
        REFERENCES route_credentials(route_id, credential_ref)
        ON DELETE RESTRICT
);
```

#### B. `route_credentials`（凭证隔离表，严禁暴露给任何只读接口）

```sql
CREATE TABLE IF NOT EXISTS route_credentials (
    credential_ref     TEXT PRIMARY KEY CHECK (credential_ref LIKE 'cred_%'),
    route_id           TEXT NOT NULL UNIQUE,                       -- 一条线路至多一条凭证记录
    canonical_endpoint TEXT NOT NULL CHECK (length(canonical_endpoint) > 0), -- NormalizeCredentialEndpoint(base_url) 或 "native:<native_provider>"
    canonical_api      TEXT NOT NULL CHECK (canonical_api IN (
                           'openai-completions',
                           'openai-responses',
                           'google-generative-ai',
                           'anthropic-messages',
                           'mistral-conversations'
                       )),
    secret_value       TEXT NOT NULL,                              -- 密钥仅存本表；不入日志、不入 app_settings、不回显
    credential_version INTEGER NOT NULL DEFAULT 1 CHECK (credential_version >= 1), -- 每次写入/轮换/撤权单调递增
    revoked_at         INTEGER NOT NULL DEFAULT 0 CHECK (revoked_at >= 0),         -- >0 表示已撤权时间戳
    updated_at         INTEGER NOT NULL,
    UNIQUE (route_id, credential_ref),                             -- 供 provider_routes 复合外键精确引用
    -- 活跃凭证必须有非空密钥；已撤权凭证必须清空密钥，杜绝撤权后残留明文
    CHECK ((revoked_at = 0 AND length(secret_value) > 0)
        OR (revoked_at > 0 AND secret_value = '')),
    FOREIGN KEY (route_id) REFERENCES provider_routes(id) ON DELETE RESTRICT
);
```

#### C. `route_selection`（当前选择与全局配置代次表，单行 `id = 1`）

```sql
CREATE TABLE IF NOT EXISTS route_selection (
    id               INTEGER PRIMARY KEY CHECK (id = 1),
    active_route_id  TEXT DEFAULT NULL CHECK (active_route_id IS NULL OR length(active_route_id) > 0),  -- NULL 表示空选择（DTO 序列化为 ""）
    active_model_id  TEXT NOT NULL DEFAULT '',                     -- 空选择时必须为 ''
    summary_route_id TEXT DEFAULT NULL CHECK (summary_route_id IS NULL OR length(summary_route_id) > 0), -- NULL 表示跟随主选择（DTO 序列化为 ""）
    summary_model_id TEXT NOT NULL DEFAULT '',                     -- summary_route_id 为 NULL 时必须为 ''
    config_version   INTEGER NOT NULL DEFAULT 1 CHECK (config_version >= 1), -- 全局配置代次，每次变更单调递增
    schema_version   INTEGER NOT NULL DEFAULT 1 CHECK (schema_version >= 1), -- 迁移版本号
    updated_at       INTEGER NOT NULL,
    CHECK (active_route_id IS NOT NULL OR active_model_id = ''),
    CHECK (summary_route_id IS NOT NULL OR summary_model_id = ''),
    CHECK (summary_route_id IS NULL OR active_route_id IS NOT NULL),
    -- 外键 + ON DELETE RESTRICT：禁止指向不存在的线路，也禁止在未原子清理 route_selection 前删除在用线路
    FOREIGN KEY (active_route_id)  REFERENCES provider_routes(id) ON DELETE RESTRICT,
    FOREIGN KEY (summary_route_id) REFERENCES provider_routes(id) ON DELETE RESTRICT
);
```

#### 2.2.1 一对一归属、空选择、删除与切换的原子事务规则（含异常态 Fail-Closed）

1. **凭证一对一归属三态不变量**：
   - `missing`（未配置）：`provider_routes.credential_ref IS NULL`，且 `route_credentials` 中无 `route_id = id` 的行。
   - `configured`（已配置）：`provider_routes.credential_ref = 'cred_xxx'`，且 `route_credentials` 存在唯一行 `(credential_ref='cred_xxx', route_id=id, revoked_at=0, secret_value != '')`。
   - `revoked`（已撤权）：`provider_routes.credential_ref = 'cred_xxx'`，且 `route_credentials` 存在唯一行 `(credential_ref='cred_xxx', route_id=id, revoked_at > 0, secret_value = '')`。
   - **写入/轮换原子步骤**（单 `BEGIN IMMEDIATE` 事务）：校验 `version`（CAS）→ 若存在旧行先将 `provider_routes.credential_ref = NULL` 并 `DELETE FROM route_credentials WHERE route_id = ?` → 生成全新 `cred_<16-hex>`（永不复用旧 `credential_ref`）并按单调递增的 `credential_version = prev + 1` 插入新行 → 更新 `provider_routes.credential_ref = new_ref, version = version + 1` → 更新 `route_selection.config_version = config_version + 1` → `COMMIT`。
2. **空选择规则**：
   - 数据库中统一用 `active_route_id = NULL, active_model_id = '', summary_route_id = NULL, summary_model_id = ''` 表达空选择（禁止写入空字符串 `''` 绕过外键）；对外 JSON DTO 统一序列化为 `""`。
   - 空选择下发起对话、摘要或发包必须 **Fail-Closed**（返回 `no_active_route` / `model_not_selected`，发包数为 0），**严禁**自动回退到表内其他线路或旧 `app_settings['main']`。
3. **原子删除规则（`DELETE /api/routes`）**：
   - 单 `BEGIN IMMEDIATE` 事务内按固定顺序执行：
     1. 校验目标线路存在且 `version` 匹配（CAS）。
     2. 若 `route_selection.summary_route_id == target`：清空 `summary_route_id = NULL, summary_model_id = ''`。
     3. 若 `route_selection.active_route_id == target`：清空 `active_route_id = NULL, active_model_id = '', summary_route_id = NULL, summary_model_id = ''`（**显式进入空选择，严禁自动切到其他线路**），同步清零预算（`ContextWindow = 0, ContextRetry = false`）并撤销既有 `catchupBook` 授权。
     4. 解除凭证引用并物理删除：`UPDATE provider_routes SET credential_ref = NULL WHERE id = target` → `DELETE FROM route_credentials WHERE route_id = target` → `DELETE FROM provider_routes WHERE id = target`。
     5. 递增 `route_selection.config_version = config_version + 1` 并 `COMMIT`。
   - 若任何一步未执行而直接 `DELETE FROM provider_routes`，外键 `ON DELETE RESTRICT` 将直接拒绝删除。
4. **原子切换规则（`POST /api/routes/select`）**：
   - 单 `BEGIN IMMEDIATE` 事务内校验 `config_version`（CAS）：
     - 若请求显式清空选择：要求 `routeId == ""`、`modelId == ""`、`summaryRouteId == ""`、`summaryModelId == ""`，写入全 `NULL`/`""`。
     - 若选择目标线路：在事务内校验 `routeId` 存在于 `provider_routes`、当前运行模式支持该线路 `api`（如 `direct` 拒绝 Pi 专用协议）、`modelId` 非空（自定义路线须在已声明清单或合法条目内）；若指定 `summaryRouteId` 亦须存在且协议兼容。
     - 更新 `route_selection`、递增 `config_version`，并原子清零预算（`SameBudgetScope` 变化）与撤销旧 `catchupBook` 授权。
5. **异常态 Fail-Closed 读取不变量**：
   - 即使数据库文件被外部工具在关闭 `foreign_keys` 的情况下篡改（出现孤儿行、`canonical_endpoint`/`canonical_api` 漂移、或 `active_route_id` 失配），服务端出站前按以下精确联合查询核验：
     `SELECT r.id, r.api, r.base_url, r.credential_ref, c.route_id, c.credential_ref, c.canonical_endpoint, c.canonical_api, c.credential_version, c.revoked_at, c.secret_value FROM provider_routes r JOIN route_credentials c ON c.route_id = r.id AND c.credential_ref = r.credential_ref WHERE r.id = ?`
   - 校验项：`r.id == expectedRouteId`、`c.route_id == r.id`、`c.credential_ref == r.credential_ref`、`c.revoked_at == 0`、`c.secret_value != ''`、`c.canonical_endpoint == expectedCanonicalEndpoint`、`c.canonical_api == r.api`。
   - **任一校验不通过立即 Fail-Closed**（返回错误、0 次外发），**严禁**读取其他线路凭证、**严禁**回退到另一条线路或旧 `app_settings['main']`。

#### 2.2.2 可复现的数据库与事务拒绝用例（SQLite `:memory:` 验收）

在 `:memory:` 库执行上述 Schema 并开启 `PRAGMA foreign_keys = ON;`、初始化线路 `rt_a`、`rt_b`、凭证 `('cred_b1', 'rt_b', ...)` 与空选择 `(1, NULL, '', NULL, '')` 后，以下用例必须全部被精确拒绝（已在本地 SQLite 实测验证）：

| 用例编号 | 复现 SQL / 场景 | 触发约束 | 预期结果 |
|---|---|---|---|
| **SQL-R1a** | `UPDATE provider_routes SET credential_ref = 'cred_b1' WHERE id = 'rt_a';`（B 持有中） | `UNIQUE(credential_ref)` | 拒绝：`UNIQUE constraint failed: provider_routes.credential_ref` |
| **SQL-R1b** | 先 `UPDATE provider_routes SET credential_ref = NULL WHERE id = 'rt_b';` 再执行 `UPDATE provider_routes SET credential_ref = 'cred_b1' WHERE id = 'rt_a';` | 复合外键 `(id, credential_ref) -> route_credentials(route_id, credential_ref)` | 拒绝：`FOREIGN KEY constraint failed`（即使 B 暂未引用，A 仍无法盗用归属 `rt_b` 的 `cred_b1`） |
| **SQL-R2** | `UPDATE provider_routes SET credential_ref = 'cred_ghost' WHERE id = 'rt_a';` | 复合外键 | 拒绝：`FOREIGN KEY constraint failed` |
| **SQL-R3** | 为已有凭证的 `rt_b` 再插入第二行 `INSERT INTO route_credentials(..., route_id='rt_b', ...)` | `UNIQUE(route_id)` | 拒绝：`UNIQUE constraint failed: route_credentials.route_id` |
| **SQL-R4** | `UPDATE route_selection SET active_route_id = 'rt_missing', active_model_id = 'm1' WHERE id = 1;`（或 `summary_route_id = 'rt_missing'`） | 外键 `REFERENCES provider_routes(id)` | 拒绝：`FOREIGN KEY constraint failed` |
| **SQL-R5** | `UPDATE route_selection SET active_route_id = '', active_model_id = '' WHERE id = 1;`（或 `summary_route_id = ''`） | `CHECK(active_route_id IS NULL OR length(active_route_id) > 0)` / `CHECK(summary_route_id IS NULL OR length(summary_route_id) > 0)` | 拒绝：`CHECK constraint failed` |
| **SQL-R6** | `UPDATE route_selection SET active_route_id = NULL, active_model_id = 'm1' WHERE id = 1;`（或主选择有效时 `summary_route_id = NULL, summary_model_id = 'm1'`） | `CHECK(active_route_id IS NOT NULL OR active_model_id = '')` / `CHECK(summary_route_id IS NOT NULL OR summary_model_id = '')` | 拒绝：`CHECK constraint failed` |
| **SQL-R7** | 选中 `rt_b` 后直接执行 `DELETE FROM provider_routes WHERE id = 'rt_b';`（未先清空 `route_selection`） | `ON DELETE RESTRICT` | 拒绝：`FOREIGN KEY constraint failed` |
| **SQL-R8** | `UPDATE route_credentials SET revoked_at = 100 WHERE credential_ref = 'cred_b1';`（未清空 `secret_value`） | `CHECK((revoked_at=0 AND length(secret_value)>0) OR (revoked_at>0 AND secret_value=''))` | 拒绝：`CHECK constraint failed` |
| **SQL-R9** | 模拟外部工具关外键篡改 `route_credentials.canonical_endpoint` 或制造孤儿 `active_route_id` 后发起请求 | 服务端出站前 Fail-Closed 校验 | 拒绝发包（0 外网请求），不读取其他线路凭证，不回退其他线路 |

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
| `AppSettings.DefaultModel` | `internal/store/sqlite.go:743` | 按 §5.1.1 区分 `ModelsSource` 与运行模式映射为 `route_selection.active_model_id` 与迁移线路的 `default_model`（`ModelsSource == ""` 托管 Pi 拆 `org/model` 为 `model`；`upstream` 与 `direct` 不拆 `/`）。工厂占位符 `"gemini-4-carbon"` 在未配置真实端点/密钥时不触发假迁移。 |
| `AppSettings.Models` | `internal/store/sqlite.go:744` | 按 §5.1.1 映射为迁移线路 `model_overrides_json.models` 中的结构化自定义模型条目（`ModelsSource == ""` 托管 Pi 仅迁入同前缀/无前缀条目并去同前缀，不剥离异前缀；`upstream` 与 `direct` 全部原样保留，不自动注入未确认能力）。 |
| `AppSettings.ModelsSource` (`"upstream"` / `""`) | `internal/store/sqlite.go:745`、`internal/agent/engine.go:199` | 迁移阶段作为**关键语义输入**决定 `DefaultModel`/`Models`/`SummaryModel` 是否按 `/` 拆分（详见 §5.1.1）；迁移完成后的新配置统一由线路 `kind` 与不透明 `modelId` 契约取代，Pi 托管投影为每条自定义线路分配独立 provider key（如 `pt-rt-<routeId>`），不再共用 `"tavern"`。 |
| `AppSettings.SummaryModel` | `internal/store/sqlite.go:760` | 按 §5.1.1 区分 `ModelsSource` 与运行模式映射为 `route_selection.summary_route_id` / `summary_model_id`（空则 `NULL/''` 跟随主选择；异前缀或未命中项严禁静默改写目标）。 |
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
| 创建/修改/删除线路、切换激活线路 | 仅顶层可信窗口（`DesktopOperator.Allows(r)` 校验 `X-PT-Operator` + 精确回环 `Origin` + `Sec-Fetch-Site: same-origin`） | 仅本机回环同源操作者（非跨域、非卡片 iframe） | **拒绝**（`403 denied`；LAN 访客不可改线路） | **严格拒绝**（`403 denied`） |
| 写入 / 轮换 / 撤销凭证 (`POST /api/routes/credentials`) | 仅顶层可信窗口（`DesktopOperator.Allows(r)`） | 仅本机回环同源操作者 | **严格拒绝**（`403 denied`） | **严格拒绝**（`403 denied`） |
| 探活线路 / 拉取模型列表 (`POST /api/routes/probe`、`POST /api/settings/models`) | **仅顶层可信窗口**（`DesktopOperator.Allows(r)`） | **仅本机回环同源操作者**（`Sec-Fetch-Site: same-origin` + 回环对端；若启用 `WebAuthToken` 亦须鉴权通过） | **严格拒绝**（`403 denied`；禁止 LAN 访客借已存凭证或任意草稿 URL 发起出站探测） | **严格拒绝**（`403 denied`；禁止卡片脚本/iframe/预设/工具借权探活） |
| 读取密钥明文 | **无此接口（永不提供）** | **无此接口（永不提供）** | **无此接口（永不提供）** | **无此接口（永不提供）** |

#### 4.1.1 Probe 可信权限边界（已存凭证模式 vs. 草稿模式严格隔离）

`POST /api/routes/probe` 虽不修改持久化状态，但会触发服务端出站网络请求并可能携带已存凭证，因此**与写接口同等受可信操作者边界保护**（桌面须过 `DesktopOperator.Allows(r)`，本地 `--web` 须回环同源，LAN 访客与任何卡片/iframe/脚本/预设/工具一律 `403 denied`），且强制区分两种**互斥模式**：

1. **已存线路探活模式（`mode: "stored"`，提供 `routeId`）**：
   - 请求体**仅允许**传入 `routeId`（禁止同时传入自定义 `baseUrl`、`api` 或 `apiKey`；若混传且试图覆盖端点/协议，一律返回 `400 credential_scope_mismatch` / `400 invalid_shape`）。
   - 服务端从 SQLite 按 §2.2.1 的 Fail-Closed 联合校验读取该 `routeId` 的 `(baseUrl, api, secret_value)`（要求 `revoked_at == 0` 且 `(canonical_endpoint, canonical_api)` 精确匹配），仅向该线路已存地址与协议发起只读探活。
   - 不得读取或借用其他线路的凭证；错误文案经 `sanitizeProbeError` 严格脱敏。
2. **草稿探活模式（`mode: "draft"`，`routeId` 为空或省略）**：
   - 请求体必须显式传入 `api`（协议白名单内）、`baseUrl`（须通过 `internal/agent/outbound.go` SSRF 校验）及可选字面量 `apiKey`（须拒绝 `!cmd` 与环境变量语法）。
   - **严格零借权**：草稿模式**严禁**查询 `route_credentials` 或 `app_settings['main'].APIKey`。即使草稿的 `baseUrl` 与 `api` 恰好与某条已存线路相同，未在本次草稿请求中显式携带 `apiKey` 时也**绝不**复用已存凭证。
   - 草稿 `apiKey` 仅在当次请求内存中短暂使用，不落盘、不入缓存、不入日志、不回显。
3. **旧接口 `POST /api/settings/models` 对齐**：
   - 同样收紧至可信操作者边界（LAN 访客与脚本 `403 denied`），拒绝未知 `providerType`，并在多线路存在时禁止借用非旧线路凭证或跨 `(baseUrl, api)` 复用密钥。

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

### 4.3 预算不继承、凭证生命周期失效语义与非原子投影恢复

#### 4.3.1 预算不继承

- `store.SameBudgetScope` 升级为比较 `(routeId, modelId, canonicalEndpoint, canonicalApi, runtimeMode, runtimeSource)`。
- 任何线路切换、模型切换、端点变更或协议变更（即使同一次请求中携带 `contextWindow`/`contextRetry`）都必须清零 `contextWindow = 0`、`contextRetry = false`。
- `agent.CatchupScope`（`internal/agent/catchup.go:51`）必须纳入 `routeId`、`api`、`credentialRef` 与 `credentialVersion`；线路或凭证发生任何变更时，`catchupBook` 中既有授权立即失效并触发 `RevokeCatchupGrant`，已发生的扣费保留不退回。

#### 4.3.2 凭证轮换、删除重建、撤权再授权对旧回合与旧进程的失效语义

每个进行中的回合在启动时绑定不可变快照 `(routeId, credentialRef, credentialVersion, configVersion)`；每次出站发包前（直连引擎发包/重试前、Pi 桥回合启动及工具续轮下一包前），必须直接回读 SQLite 核验该快照，按以下矩阵强制执行失效语义：

| 生命周期操作 | SQLite 状态变化 | 本进程进行中的旧回合 | 本进程空闲 Pi Worker 池 | 共享同一 `--data-dir` 的旧进程 / 缓存快照 | Catchup / 预算授权 |
|---|---|---|---|---|---|
| **1. 凭证轮换**（对现有线路 `action: "set"` 写入新 Key） | 同 `routeId`；分配**新** `credential_ref`（永不复用旧 ref），`credential_version` 单调 `+1`，`revoked_at = 0`，`config_version++`；原子重写托管投影。 | 已发出的单个在途 HTTP 包不回滚；但在**下一次工具续轮、重试或子请求前**检测到 `credentialRef`/`credentialVersion` 变化 → **立即中止旧回合**（绝不沿用旧 Key，也不在未重新获批的旧回合中静默切到新 Key）。 | 立即退休并销毁全部空闲 worker；正在跑的 worker 标 `retireAfterTurn`（下包前中止）。 | 出站前回读 SQLite 发现 `credential_ref`/`credential_version` 失配 → **发包前立即拒绝**；须重载最新状态并通过投影版本门禁后方可发起新回合。 | `CatchupScope` 含 `credentialVersion` → 旧授权立即失效；不继承旧授权。 |
| **2. 删除并重建**（删除线路 A，再以完全相同的名称/URL/协议/模型新建线路 A'） | 删除时物理删除 `route_credentials` 与 `provider_routes`、清空激活选择、`config_version++`；重建分配**全新** `routeId`（`rt_new != rt_old`），`credential_ref = NULL`（`missing`）。 | 绑定 `rt_old` → 下包前回读 SQLite 发现 `rt_old` 不存在 → **立即中止**（`route_not_found`）；绝不按显示名/URL 自动重绑到 `rt_new`。 | 删除时立即退休销毁全部空闲 worker；重建时再次触发指纹更新。 | 持 `rt_old` 快照的旧进程回读 SQLite 发现 `rt_old` 不存在 → **发包前立即拒绝**，既不能复活旧 Key，也不能越权借用 `rt_new`。 | `rt_old` 授权永久作废；`rt_new` 从零预算（`contextWindow=0, contextRetry=false`）起步。 |
| **3. 撤权后再授权**（`action: "revoke"` 后再次对同一 `routeId` 执行 `action: "set"`） | 撤权：`revoked_at = now_ms`、`secret_value = ''`、`credential_version` `v1 → v2`、`config_version++`、投影移除密钥。再授权：分配**全新** `credential_ref`（`cred_new != cred_old`）、`revoked_at = 0`、`credential_version` **单调递增 `v2 → v3`**（绝不重置为 1）、`config_version++`。 | 撤权期（`v2`）：检测到 `revoked_at > 0` 立即中止（`credential_revoked`）。**再授权后（`v3`）**：撤权前启动、持有 `(cred_old, v1)` 的旧回合**仍然永久拒绝**（`cred_old != cred_new` 且 `v1 != v3`），再授权**绝不复活**撤权前的旧回合。 | 撤权时立即销毁全部空闲 worker；仅在再授权完成且投影核对通过 `V_db` 后才允许拉起新 worker。 | 持 `(cred_old, v1)` 的旧进程快照无论面对 `v2`（已撤权）还是 `v3`（已再授权）均校验失败 → **永久失效**，禁止静默用新 Key 续跑旧会话请求。 | 撤权时立即撤销 `catchupBook`；再授权后旧授权因 `credentialRef`/`credentialVersion` 不匹配**绝不复活**，须重新发起新授权。 |

#### 4.3.3 非原子落盘断点、版本核对、恢复顺序与恢复前禁发规则

由于 **① SQLite 提交（`V_db`）→ ② 托管投影文件替换（`<data-dir>/pi/models.json` 及托管凭证投影）→ ③ 管理标记文件更新（`<data-dir>/pi-models-managed.json`）** 跨数据库与文件系统，并非单一原子操作，必须通过**版本号 + 内容摘要 + 启动/发包前核对门禁**保证崩溃可恢复且绝不误用旧投影发包：

1. **三步落盘顺序与管理标记 v2 结构**：
   - 步骤 ①：SQLite `BEGIN IMMEDIATE ... COMMIT`，原子提交线路/凭证/选择变更并递增 `route_selection.config_version` 至 `V_db`。
   - 步骤 ②（仅非 `direct` 且非 `manual` 时）：根据 SQLite `V_db` 确定性生成目标投影字节，按 `写同目录临时文件 (*.tmp) → fsync 临时文件 → 原子 rename 覆盖目标文件 → fsync 父目录` 替换托管文件。
   - 步骤 ③：同样以 `临时文件 → fsync → 原子 rename → fsync 父目录` 更新 `pi-models-managed.json`（`version: 2`），记录：
     - `version`: `2`
     - `managed`: `true`
     - `configVersion`: `V_marker`（必须等于生成该投影时的 `V_db`）
     - `modelsSha256`: 托管 `models.json` 的 SHA-256
     - `credentialProjectionSha256`: 托管凭证投影文件的 SHA-256（无独立文件时为空串）
     - `projectionDigest`: SQLite 在 `V_marker` 时全部托管线路与凭证状态的确定性摘要
   - 步骤 ④：`runtimeFingerprintForScope`（`internal/pirpc/runtime_fingerprint.go`）纳入 `models.json`、托管凭证投影与 `pi-models-managed.json` 的字节哈希，主动退休旧 Pi worker 池。

2. **各崩溃断点的版本核对与恢复矩阵**：

| 崩溃断点 | 磁盘实际状态 | 检测与版本核对规则 | 确定性恢复顺序 | 恢复前发包规则 |
|---|---|---|---|---|
| **BP-1：SQLite 提交前崩溃** | SQLite=`V_old`；投影=`V_old`；标记=`V_old`（哈希匹配）；可能残留 `*.tmp`。 | `V_db == V_marker` 且 `sha256(投影) == marker.modelsSha256`。 | SQLite 自动回滚未提交事务；清理残留 `*.tmp` 文件；无需重写投影。 | 正常按 `V_old` 运行（失败的写请求已向调用方报错）。 |
| **BP-2：SQLite 已提交（`V_new`），托管投影替换前崩溃** | SQLite=`V_new`；投影仍为 `V_old`（含旧密钥/旧线路！）；标记仍为 `V_old`（哈希匹配旧投影）。 | `V_db (V_new) != V_marker (V_old)` 且 `sha256(投影) == marker.modelsSha256` → 判定为 **`managed_stale`**（确认仍是托管文件，仅落后于数据库）。 | ① 清理 `*.tmp` → ② 从 SQLite `V_new` 重新生成并原子替换投影文件 → ③ 原子更新 `pi-models-managed.json` 至 `V_new` 与新哈希 → ④ 退休全部旧 Pi worker。 | **严禁使用旧投影发包**：在恢复完成并满足 `V_marker == V_db` 且哈希一致前，**Fail-Closed 阻断**一切 Pi RPC 发包与旧 worker 复用（若磁盘满/权限错误导致恢复失败，返回 `projection_sync_pending` / `config_out_of_sync`，0 次外发）。 |
| **BP-3：托管投影已替换（`V_new`），管理标记更新前崩溃** | SQLite=`V_new`；投影已是 `V_new`；标记仍为 `V_old`（`marker.modelsSha256 != sha256(投影)`）。 | **防误判关键规则**：不得仅因 `sha256(投影) != marker.modelsSha256` 就草率判为 `"manual"`！先计算 `expected = buildManagedProjection(V_db)`：若 `marker.managed == true` 且 `V_marker < V_db` 且 `sha256(投影) == sha256(expected)`，判定为 **`managed_pending_marker`**。 | ① 确认磁盘投影字节与 `expected(V_db)` 哈希完全一致 → ② 原子更新 `pi-models-managed.json` 至 `V_new` 与对应哈希 → ③ 退休全部旧 Pi worker。 | **严禁在标记核对完成前发包**：未完成步骤 ①② 核验前，禁止派发 Pi RPC 请求。 |
| **BP-4：管理标记已更新（`V_new`），旧 worker 尚未退休前崩溃/竞态** | SQLite=`V_new`；投影=`V_new`；标记=`V_new`；但内存/旧进程中存在 `V_old` 时启动的 Pi worker。 | `runtimeFingerprintForScope` 发现 `models.json`/`pi-models-managed.json` 哈希变化，worker 指纹 != 当前指纹。 | 销毁旧 worker 并以 `V_new` 投影拉起新 worker。 | 发包前门禁校验 `worker.fingerprint == currentFingerprint` 且 `V_marker == V_db`，绝不复用旧 worker。 |
| **BP-5：真实手工维护文件（`manual`）** | `models.json` 存在，但标记不存在（或 `managed != true`），或 `sha256(models.json)` **既不等于** `marker.modelsSha256` **也不等于** `sha256(expected(V_db))`。 | 精确判定为 **`manual`**。 | **严禁**覆盖或修改 `models.json` 与标记；向 UI 返回 `piModelsConfig: "manual"` 提示。 | 保持非托管原样，不自动注入凭证。 |

3. **恢复前禁发门禁（Pre-Recovery Outbound Gate）**：
   - 进程启动时及每次 Pi RPC 回合启动 / 工具续轮 / `GenerateRaw` 发包前，均须执行投影新鲜度门禁：读取 SQLite `V_db`，若处于托管模式且存在 `BP-2`/`BP-3` 不一致，先按上表顺序同步恢复；**恢复未成功则硬失败（Fail-Closed）**，严禁携带 `V_old` 投影向任何上游发包。
   - 独立 `direct` 模式不依赖 Pi 托管投影文件，但每次出站前直接回读 SQLite 执行 §2.2.1 联合校验与 §4.3.2 生命周期校验。

---

## 5. 幂等旧配置迁移与回退策略

### 5.1 迁移输入分类与处理规则

迁移在 `Store.Open`（或显式初始化阶段）内通过单个 SQLite `IMMEDIATE` 事务执行，以 `route_selection.schema_version` 与迁移标记保证幂等：

| 旧库场景 | 识别条件 | 迁移结果（确定性、幂等） |
|---|---|---|
| **1. 全新空库 / 未改动的工厂默认** | `app_settings['main']` 不存在，或仅含工厂默认占位（`BaseURL == "http://127.0.0.1:8790/v1"`、`APIKey == ""`、`DefaultModel == "gemini-4-carbon"`、`ModelsSource == ""`） | 初始化 `route_selection(schema_version=1, active_route_id=NULL, active_model_id='', summary_route_id=NULL, summary_model_id='')`，**不**创建虚假线路或假凭证，**不**发起任何联网请求。 |
| **2. 旧 OpenAI / Gemini 单配置** | `app_settings['main']` 含用户配置的有效 `BaseURL` 或 `APIKey` 或非占位 `DefaultModel`，且 `ProviderType` 为 `""`/`"openai"`/`"gemini"` | 在 `provider_routes` 中以确定性 ID `rt_legacy_v1` 创建 1 条 `kind="custom"` 线路；`api` 按映射规则转为 `"openai-completions"` 或 `"google-generative-ai"`；`APIKey`（若非空）迁入 `route_credentials` 并绑定 `(rt_legacy_v1, canonicalEndpoint, api)`；**默认选择、模型列表与摘要模型严格按 §5.1.1 区分 `ModelsSource == ""` 与 `ModelsSource == "upstream"` 以及运行模式分别映射**，绝不一律当作裸 ID。 |
| **3. 独立直连模式** | `RuntimeMode == "direct"` | 完整保留 `RuntimeMode == "direct"`；**不**创建或修改 `<data-dir>/pi/` 下的任何文件，**不**要求随包或外部 Pi 存在；由于旧直连模式从未按 `/` 拆分 `org/model`，无论 `ModelsSource` 为何，默认模型、列表和摘要模型均保持原样不拆分。 |
| **4. 非托管 / 手工 Pi 配置** | `<data-dir>/pi/models.json` 被 `inspectPiModelsConfig` 判定为 `"manual"`，或用户处于显式外部个人 Pi 模式 | **严禁**覆盖、删除或向该文件注入凭证，也**严禁**将当前选择重映射到 `pt-rt-*` 托管 provider（否则会改变用户手工配置中的真实目标）；保留原文件与原 `(provider, model)` 解析目标，并在接口返回 `piModelsConfig: "manual"` 提示。 |
| **5. 重复执行迁移（升级两次）** | `route_selection.schema_version >= 1`（或 `rt_legacy_v1` 已存在） | 严格空操作（no-op）：不重复插入线路、不对已迁移的 `modelId` 做二次 `/` 拆分、不覆盖用户升级后新建/编辑的线路、不重置 `config_version`。 |

#### 5.1.1 两种 `ModelsSource` 下默认选择、列表与摘要模型的精确映射表

根据现有代码实测（`internal/webui/server.go:145-205` `buildPiModelsJSON`、`internal/agent/engine.go:199-240` `resolveManagedPiModel`/`resolveRequestedModel`、`internal/agent/magic_context.go:440-443`），同一个 `org/model` 在两种 `ModelsSource` 下的旧托管实际目标完全不同：
- **`ModelsSource == ""`（托管 Pi）**：按首个 `/` 拆分为 `provider = "org"`、`model = "model"`（发往上游的模型名为 `"model"`）；无 `/` 时 `provider = "tavern"`、`model = "<bare>"`；`Models` 列表中仅 `prefix == defaultProvider` 或无 `/` 的条目写入该 provider，不同前缀条目被排除。
- **`ModelsSource == "upstream"`（托管 Pi）**：不拆 `/`（`opaqueIDs = true`），全部写入 `provider = "tavern"`、`model = "org/model"`（`resolveManagedPiModel` 拼为 `"tavern/org/model"`，发往上游的模型名保持完整 `"org/model"`）。
- **独立 `direct` 模式**：无论 `ModelsSource` 为何，均不拆 `/`，原样作为上游 `model` 发送。

因此，迁移必须同时依据 `(ModelsSource, RuntimeMode, piModelsConfig)` 执行以下精确映射，确保迁移前后发往上游与 Pi 的实际目标完全不变：

| 字段 | 旧值示例 | `ModelsSource == ""` + 托管 Pi（`managed`/`missing`） | `ModelsSource == "upstream"` + 托管 Pi（`managed`/`missing`） | 独立 `direct` 模式（任意 `ModelsSource`） | 非托管 Pi（`manual` / 外部 Pi） |
|---|---|---|---|---|---|
| **默认选择 (`DefaultModel`)** | `"org/model"` | 拆分为 `legacyProvider="org"`，迁入 `rt_legacy_v1`：`default_model = "model"`、`active_model_id = "model"`（Pi 投影 `providers["pt-rt-rt_legacy_v1"].models` 含 `id: "model"`，发往上游仍为 `"model"`；并在迁移元数据记录 `legacyProvider="org"` 以供核对）。 | **不拆 `/`**：迁入 `rt_legacy_v1`：`default_model = "org/model"`、`active_model_id = "org/model"`（Pi 投影 `providers["pt-rt-rt_legacy_v1"].models` 含 `id: "org/model"`，发往上游仍为 `"org/model"`）。 | **不拆 `/`**：`default_model = "org/model"`、`active_model_id = "org/model"`（上游仍收 `"org/model"`）。 | 不改写 `models.json`，不强制切到 `pt-rt-*`；保持原有 `provider=org, model=model` 目标不变。 |
| **默认选择 (`DefaultModel`)** | `"my-model"`（无 `/`） | `legacyProvider="tavern"`，`default_model = "my-model"`、`active_model_id = "my-model"`（上游仍收 `"my-model"`）。 | `default_model = "my-model"`、`active_model_id = "my-model"`（上游仍收 `"my-model"`）。 | `default_model = "my-model"`、`active_model_id = "my-model"`。 | 保持原非托管解析目标不变。 |
| **模型列表 (`Models`)** | `["org/model", "org/model-2", "bare-3", "other/ext-4"]`（假设默认 `org/model`） | 同前缀 `"org/model"` → `id: "model"`、`"org/model-2"` → `id: "model-2"`；无前缀 `"bare-3"` → `id: "bare-3"`；**异前缀 `"other/ext-4"`（`other != org`）**：旧 `buildPiModelsJSON` 并未将其写入 `providers["org"]`，迁移**严禁**剥离 `"other/"` 混入 `rt_legacy_v1`（按非本线路条目跳过并记录迁移提示，避免改写其原目标）。 | **全部不拆 `/`、全部保留**：`"org/model"`、`"org/model-2"`、`"bare-3"`、`"other/ext-4"` 均原样作为 `rt_legacy_v1` 的 `models[].id`（与旧 `providers["tavern"]` 完全一致）。 | **全部不拆 `/`、全部保留**：原样迁入 `rt_legacy_v1.models[].id`。 | 不覆写 `manual` `models.json`；保留用户手工模型列表。 |
| **摘要模型 (`SummaryModel`)** | `""`（空） | `summary_route_id = NULL, summary_model_id = ''`（跟随主选择）。 | `summary_route_id = NULL, summary_model_id = ''`（跟随主选择）。 | `summary_route_id = NULL, summary_model_id = ''`。 | 跟随原主选择。 |
| **摘要模型 (`SummaryModel`)** | 等于 `DefaultModel` 或同前缀 `"org/sum"` | 对应 `summary_route_id = rt_legacy_v1, summary_model_id = "sum"`（若等于默认则可归一化为 `NULL/''` 或显式 `"model"`，发往上游同为 `"sum"`/`"model"`；若 `"sum"` 不在列表则补入 `rt_legacy_v1.models`）。 | 位于 `DefaultModel`/`Models` 中时：`summary_route_id = rt_legacy_v1, summary_model_id = "org/sum"`（**不拆 `/`**，与旧 `resolveManagedPiModel` 拼 `tavern/org/sum` 一致）。 | `summary_route_id = rt_legacy_v1, summary_model_id = "org/sum"`（**不拆 `/`**）。 | 保持原非托管解析目标不变。 |
| **摘要模型 (`SummaryModel`)** | 异前缀 `"other/sum"`（或 `upstream` 下**不在** `DefaultModel`/`Models` 中的 `"other/sum"`） | 旧托管 Pi 中 `"other/sum"` 指向 `provider=other, model=sum`，并非 `providers["org"]`；迁移**严禁**静默剥离 `"other/"` 发往 `rt_legacy_v1`！若无法解析为已有原生路线，保留 `summary_route_id = NULL` 并输出明确迁移警告（或拒绝静默改目标），不改变真实目标。 | 旧 `resolveManagedPiModel` 仅对命中 `DefaultModel`/`Models` 的字符串加 `tavern/`，未命中则原样交给 Pi；迁移同样**严禁**静默将其重路由到 `rt_legacy_v1`，与左列一致采用显式警告/不静默改目标策略。 | 直连模式下所有模型均走同一自定义端点：`summary_route_id = rt_legacy_v1, summary_model_id = "other/sum"`（原样）。 | 保持原非托管解析目标不变。 |

### 5.2 回退兼容、重升一致性与防密钥泄漏红线

- **旧版回退兼容**：旧版二进制只读 `app_settings['main']`，不感知 `provider_routes`/`route_credentials` 新表。迁移时**保留** `app_settings['main']` 中原始单配置字段（`ModelsSource`、`DefaultModel`、`Models`、`SummaryModel` 及全局偏好），且：
  - 升级后用户若新增了**其他账号/其他线路**，**严禁**将新账号的 `secret_value`、模型或地址回写到 `app_settings['main']`（防止回退旧版后把账号 B 的密钥错发给旧版配置的地址）。
  - 回退旧版后，旧版仍按 `app_settings['main']` 的原 `ModelsSource` 与 `DefaultModel`/`Models`/`SummaryModel` 解析（若旧版触发 `syncManagedPiModels`，会以 v1 标记写回 `providers["org"]` 或 `providers["tavern"]`），**实际目标不变**。
- **回退后再重升**：重新运行新版二进制时：
  - SQLite 中 `route_selection.schema_version >= 1` 且 `provider_routes`/`route_selection` 完好 → 迁移为严格 no-op（不重复迁移、不对已迁移 `modelId` 二次拆 `/`）。
  - 若旧版期间曾将托管 `pi-models-managed.json` 写回 `version: 1`（或哈希变化但仍属 v1 托管文件），新版启动时的投影核对门禁（§4.3.3）检测到 `V_marker != V_db`（或标记 `version: 1`）后，自动按 SQLite `V_db` 重新生成 v2 托管投影（绝不触碰真正的 `manual` 文件），恢复后实际发包目标与首次升级完全一致。
- **写入中断恢复**：SQLite 迁移在单 `BEGIN IMMEDIATE` 事务内原子提交（中途崩溃自动回滚）；托管 Pi 投影与管理标记遵循 §4.3.3 断点恢复顺序与恢复前禁发门禁。

### 5.3 迁移、约束、断点恢复与生命周期验收矩阵（P1 实施 PR 必测，0 真实模型调用）

全部用例均在隔离临时目录与合成数据（伪造本地回环桩或 `:memory:` SQLite，**0 真实密钥、0 真实模型请求、费用 $0**）下自动化执行：

1. **数据库约束与异常态拒绝（对应 §2.2.2）**：
   - 覆盖 `SQL-R1a` / `SQL-R1b`（A 盗用 B 的 `credential_ref`，含 B 置空后盗用）、`SQL-R2`（悬空 ref）、`SQL-R3`（同线路双凭证）、`SQL-R4`（悬空 `active_route_id`/`summary_route_id`）、`SQL-R5`/`SQL-R6`（非法空选择）、`SQL-R7`（未清选择删在用线路）、`SQL-R8`（撤权保留明文）、`SQL-R9`（外部篡改库后 Fail-Closed，0 外发、不读错号、不回退他线）。
2. **两种 `ModelsSource` 精确迁移与目标不变性（对应 §5.1.1）**：
   - 同一个 `org/model` 分别在 `ModelsSource == ""`（托管 Pi）与 `ModelsSource == "upstream"`（托管 Pi）下迁移，验证默认选择、模型列表（含同前缀、无前缀、异前缀）及摘要模型映射到上游的实际 `model` 与协议完全不变。
   - 分别验证独立 `direct` 模式与 `manual` 非托管 `models.json`：验证 `manual` 文件字节哈希不变、实际 `(provider, model)` 目标不被改写为 `pt-rt-*`、外网请求为 0。
   - 验证**升级两次**（不重复插行、不对 `a/b/c` 二次拆 `/`）、**重启一致性**、以及**回退旧版再重升**（旧版不读到新账号密钥，重升后目标与多线路完好，v1 托管标记可干净恢复为 v2）。
3. **非原子落盘断点与恢复前禁发（对应 §4.3.3）**：
   - 注入 **BP-1**（SQLite 提交前失败）、**BP-2**（SQLite 提交后、投影 rename 前崩溃）、**BP-3**（投影 rename 后、标记 rename 前崩溃，验证识别为 `managed_pending_marker` 而非误判 `"manual"`）、**BP-4**（标记更新后旧 worker 仍存活）与 **BP-5**（真实手工修改 `models.json`）。
   - 验证在 BP-2 / BP-3 恢复完成前，模拟恢复失败（只读目录）时出站发包被 **Fail-Closed 阻断**（0 次外发，严禁使用旧投影发包）。
4. **凭证生命周期失效语义（对应 §4.3.2）**：
   - **轮换**：旧回合下包前中止、空闲 worker 销毁、共享 `--data-dir` 的旧进程快照发包前被拒、`catchupBook` 失效。
   - **删除并重建同名同址线路**：新线路获得新 `routeId` 与 `missing` 状态，旧回合/旧进程被拒且绝不复用旧 Key 或误绑新线路，预算清零。
   - **撤权后再授权**：撤权期阻断；再授权后 `credential_ref` 更换且 `credential_version` 单调递增，验证**撤权前**捕获的旧回合/旧进程/旧 catchup 授权在再授权后**仍被永久拒绝**（绝不复活）。
5. **Probe 与写入口可信权限边界（对应 §4.1 & §4.1.1）**：
   - 验证 LAN 访客、跨域/无 `X-PT-Operator` 桌面请求、卡片 iframe / 脚本 / 预设调用 `POST /api/routes/probe`、`POST /api/settings/models` 与所有写路由均返回 `403 denied`（0 次出站探活）。
   - 验证 `mode: "stored"` 混传篡改 `baseUrl`/`api` 返回 `400`；验证 `mode: "draft"` 即使命中已存地址/协议且 `apiKey` 为空也**绝不**借用已存凭证。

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
| `POST /api/routes/probe` | `false` | **仅可信操作入口**（桌面 `X-PT-Operator` / 本机回环同源；LAN 访客、卡片/iframe/脚本/预设一律 `403 denied`，见 §4.1.1） | 互斥二选一：`mode="stored"` 仅传 `routeId`（禁改地址/协议/密钥）；`mode="draft"` 传 `api` + `baseUrl` + 可选字面量 `apiKey`（严禁借用已存凭证） | `models`, `api`, `routeId` | `400 invalid_shape`、`400 credential_scope_mismatch`、`400 unsupported_protocol`、`400 invalid_outbound_url`、`403 denied`、`404 route_not_found`、`502 upstream_probe_failed`（脱敏） |

### 6.2 现有路由同步变更计划

1. `GET /api/settings`：继续返回无密钥的全局设置，补充当前激活线路只读摘要与 `configVersion`，保持既有字段兼容。
2. `POST /api/settings`：明确收窄为全局 RP/运行时偏好更新；若请求体携带旧线路字段，受可信入口与旧表单隔离边界约束（禁止借旧表单改写多线路凭证或窃取另一线路密钥）。
3. `POST /api/settings/models`：收紧至可信操作入口（桌面 `DesktopOperator` / 本地回环同源，LAN 访客与脚本 `403 denied`，见 §4.1.1），收紧协议校验，拒绝未知 `providerType`（不再默认按 OpenAI `/models` 发包）；保留三维凭证域不复用规则。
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

- [ ] **身份、Schema 与数据库强约束**：确认 `routeId` / `nativeProvider` / `api` / `modelId` 四维分离、`PRAGMA foreign_keys = ON`、复合外键 `(id, credential_ref) -> route_credentials(route_id, credential_ref)`、`route_selection` 空选择 `NULL` 与 `ON DELETE RESTRICT`、异常态 Fail-Closed 及 `SQL-R1a`–`SQL-R9` 拒绝用例。
- [ ] **旧配置双来源映射与非托管保真**：确认 `ModelsSource == ""` 与 `"upstream"` 下默认选择、列表与摘要模型的精确映射（§5.1.1），以及升级两次、回退再升与 `manual`/外部 Pi 不改变实际目标。
- [ ] **非原子落盘恢复与生命周期失效**：确认 `BP-1`–`BP-5` 断点检测（含 `managed_pending_marker` 防误判）、恢复顺序、恢复前禁发门禁，以及轮换、删除重建、撤权再授权对旧回合/旧进程/旧授权的永久失效语义。
- [ ] **信任边界与 Probe 独立复核**：确认桌面 `DesktopOperator`、本地回环 `--web`、非回环 LAN 访客、卡片/脚本与旧表单的读写及 Probe（`stored` vs `draft` 零借权）权限矩阵。
- [ ] **Pi 投影与安全红线**：确认同供应商多账号在托管 `<data-dir>/pi/models.json` 与托管凭证文件中的投影键规则、拒绝 `!cmd` 与环境变量展开，及不覆盖 `manual` 文件。
