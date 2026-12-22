# 配色包（Palette Packs）与 THEME-1 v1

THEME-1 是经典界面的**受限纯视觉配色包**：只允许给经典深、浅两种界面叠加一组内联颜色，不携带样式表、脚本、图片、布局或行为。偏好保存在酒馆独立设置中，**不做卡片绑定**，也不随角色卡、存档或分支变化。其他布局与第三方交互界面继续挂起，另见 THEME-2。

v1 的边界是固定的：

- 一个包就是单个 `.ptui` 或 `.json` 文件，UTF-8 无 BOM，最大 4096 字节，严格 JSON。
- 只接受固定结构和下面列出的字段；禁止重复键、未知字段、大小写变体、`null` 和任何多余字段。
- 资源只有内联的 `dark` 与 `light` 两个颜色值；不接受任意路径、CSS、HTML、JS、URL 或外部资源，也不提供任意脚本、任意样式、卡片绑定或外部请求。
- 文件只是纯数据；宿主不得把字段值拼进选择器、样式表或脚本，只能作为已校验的颜色值使用。

## 最小模板

仓库中的最小模板是 [examples/palettes/harbor.ptui](../examples/palettes/harbor.ptui)，内容可直接复制修改：

```json
{
  "apiVersion": 1,
  "id": "harbor",
  "name": "港湾",
  "version": "1.0.0",
  "resources": {
    "dark": "#81C4EA",
    "light": "#225785"
  }
}
```

所有字段必填，嵌套对象也只能包含下列字段：

| 字段 | 规则 |
| --- | --- |
| `apiVersion` | 数字字面量 `1`，不接受字符串、`1.0`、`true` 或其他数字 |
| `id` | `^[a-z][a-z0-9-]{0,31}$`；保留字不可用：`dark`、`light`、`cassette`、`crimson`、`sky`、`default` |
| `name` | 1～32 个字符，仅限 U+4E00～U+9FFF、ASCII 字母数字、空格与短横线 `-`；不得首尾空格 |
| `version` | 三段十进制数字，以点分隔，每段 1～3 位，例如 `1.0.0` |
| `resources.dark` | `#` 加 6 位十六进制颜色；相对深色背景 `#1f1c19` 的 WCAG 对比度不低于 `4.5` |
| `resources.light` | `#` 加 6 位十六进制颜色；相对浅色背景 `#faf7f0` 的 WCAG 对比度不低于 `4.5` |

颜色只做内联叠加，宿主不解析任意 CSS 值；对比度按 WCAG 相对亮度公式计算。最大同时保留 12 个配色包。

## 创建者快速预览与安装

1. 复制上面的最小模板为 `.ptui` 或 `.json` 文件，只改 `id`、`name`、`version` 和两个颜色值。
2. 离线校验（不联网、不读个人配置、不依赖其他工作树）：

   ```sh
   python scripts/check_palette.py examples/palettes/harbor.ptui
   ```

   校验通过时退出码为 `0`，输出 `{"ok":true,"pack":{...}}`；被拒绝时为 `1`；用法错误或文件不存在、不可读为 `2`。失败输出只含固定的错误码和字段名，不回显文件原文、路径或参数。
3. 在酒馆界面按 **外观 → 自定义配色 → 导入 → 预览 → 安装 → 启用** 操作。导入后先预览：预览只校验并返回规范化对象，不写入设置、不替换当前启用包。确认效果后再安装；安装**不自动启用**，只是把包加入列表，仍需在列表中手动启用。启用后若效果不满意，选择空项或删除当前包即可**恢复默认**。全程无需手改配置文件。
4. 修改校验器或文档后跑离线回归：

   ```sh
   python scripts/test_palette.py
   ```

校验器只用 Python 标准库，不输出不可信内容，也不发起任何网络请求。支持的错误码包括：`usage_error`、`file_type`、`file_not_found`、`file_unreadable`、`file_too_large`、`utf8_bom`、`invalid_utf8`、`json_invalid`、`json_duplicate_key`、`json_non_finite_number`、`top_level_not_object`、`missing_field`、`unknown_field`、`field_case_variant`、`null_not_allowed`、`invalid_type`、`invalid_api_version`、`invalid_id`、`reserved_id`、`invalid_name`、`invalid_version`、`invalid_color`、`contrast_too_low`。运行 `python scripts/check_palette.py` 可做兼容检查；宿主设置接口必须复用同一套校验规则，并把负向用例纳入回归。

## 宿主设置接口约定（v1）

偏好存于酒馆独立设置，不写入角色卡或存档；经典深浅两种界面共用这一份独立偏好。接口路径为 `/api/settings/palettes`：

- `GET /api/settings/palettes` 直接返回当前状态，初始为空状态：

  ```json
  {"revision": 0, "active": "", "packs": []}
  ```

- `POST /api/settings/palettes` 必须严格解析 JSON（拒绝重复键、`null` 与未知字段），请求体最大 8192 字节。请求由 `action` 区分：
  - `{"action": "preview", "pack": { ... }}`：只校验，不写入，返回 `{"pack": <通过验证的对象>}`。
  - `{"action": "install", "revision": <int>, "pack": { ... }}`：校验后安装到列表，**不自动启用**；`id` 重名拒绝；超过最大 12 包拒绝。
  - `{"action": "select", "revision": <int>, "id": "<id>"}`：切换当前启用包；`id` 为空串 `""` 时恢复默认。
  - `{"action": "remove", "revision": <int>, "id": "<id>"}`：从列表删除；若删除的是当前启用包则恢复默认（`active` 回到 `""`）。

`install`、`select`、`remove` 三个修改动作都返回完整状态 `{revision, active, packs}`，成功时 `revision` 自增；携带过时的 `revision` 一律返回 HTTP `409`。任何错误都返回脱敏错误信息，不泄漏原始请求体、颜色原文、路径或内部细节。预览不修改 `revision` 与状态。

## 明确不做

- 不支持任意样式表、CSS 注入、HTML 片段、JavaScript 或外部请求。
- 不支持卡片绑定、按卡推荐或自动切换；不引入远程主题商店或在线安装。
- 其他布局与第三方交互界面暂不纳入 THEME-1；交互界面隔离另行评审（THEME-2）。

## 本地验收（`89257fb`，未发布）

- `python scripts/test_palette.py` 32 项，`node scripts/test-palettes.mjs` 11 项。接口新增后 `python scripts/check_http_api.py` 识别 63 条，清单测试 8 项。全量 Go 184 项通过，跳过的 4 项外部 Pi 测试在隔离 CLI 另跑通过；浏览器 31 项。
- `python scripts/test-palette-live.py --binary <新构建的 exe>` 和加 `--desktop` 分别在 Edge 与 WebView2 校验：预览不写入、安装不启用、手动选择、换布局时挂起、草稿与 iframe 保留、进程重启、恢复默认、删除生效中的包。双端均拒绝非法路径、错误版本、外部 URL、额外样式和重复字段，确认失败不改已生效配置。
- 360×800 和 1440×900 确认预览不溢出。集成时另复现并修复了超限包被规范化缩小后获准、迟到初始读取覆盖新选择、安装按钮背景被全局样式清空三个问题。运行时 `pack` 限制按 JSON 对象本身字节数，导入文件按全文件字节数。
