# B4 扩展运行时验证记录（2026-12-20）

范围：随包 Pi 运行时的受控扩展、Skills、MCP 与扩展交互桥。未把任意 `agentDir` 扩展或全局 `read` 默认打开；只使用运行时清单中显式批准的路径和本地无害 fixture。

## 已验证（隔离目录 + 合成上游/本地进程，无真实模型）

- 批准清单：`runtime-resources.json` 仅接受位于 Pi 目录内的扩展、Skill 目录和 MCP 配置；路径逃逸、非法配置和未列目录被拒绝（`internal/pirpc/resources_test.go`）。
- 批准扩展：随包运行时加载合成批准扩展并触发 `select/confirm/input/editor` 对话框（`TestRealPiExtensionUIDialogs`、`TestBundledRuntimeLoadsHostApprovedExtensionAndDialog`）。
- 扩展交互桥：通知类不阻塞；对话框按唯一 ID、会话作用域响应；取消/超时/回合结束清理；切会话和迟到回答被拒绝（`internal/pirpc/extension_ui_test.go`、`internal/webui/extension_ui_stream_test.go`）。
- Skill 按需加载：系统提示只出现名称与描述，`skill_read` 工具读取批准 Skill 全文后才进入后续模型请求（`TestBundledRuntimeLoadsApprovedSkillOnDemand`）。
- MCP：批准本地 stdio MCP 服务连接成功，工具调用参数与结果往返正确（`TestBundledRuntimeConnectsApprovedMCPTool`）。
- 月末结算样本：批准 Skill + 本地 MCP + 合成上游跑 `100 + 3×12 − 3×2 = 130` 与 `100 + 3×12 − 3×3 = 127` 两轮；确认闲聊首轮不加载 Skill 全文、结算轮读到 Skill 规则、MCP 收到参数并返回结果、`update_vars` 持久化余额与变量账本快照一致（`TestBundledShopMonthlySettlementWithApprovedSkillAndMCP`）。

## 未验/边界

- 真实商业模型未参与 B4 样本；以上为合成上游按脚本触发的工具调用，证明运行时/宿主链路，不等同模型能力评测。
- 从已启动进程运行时移除批准清单不会热卸载已加载脚本；需要重启 Pi 进程后生效。撤权后的宿主工具写入仍遵守 B3 回合授权/拒绝路径，但本轮未追加独立的「运行时撤权后写操作」端到端样本。
- 仅验证 Windows x64 随包运行时与外部 Pi 对照路径；其他平台仍待各自构建与门禁。

## 提交

- `5e3f839` 运行时资源、扩展、Skills、MCP 与交互桥实现及真实运行时测试
- `3086a7c` SSE/HTTP/前端扩展对话框桥接与会话作用域响应
- `ffbc22f` 月末结算样本验证
- `6884c09` 前端对话框字符串换行修复
