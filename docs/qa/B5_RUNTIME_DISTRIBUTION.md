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
