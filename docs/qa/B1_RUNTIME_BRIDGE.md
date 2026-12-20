# B1 运行时桥接与隔离验证记录

日期：2026-12-20。实现提交：`23df770`。门禁：G0、G1、G2 启动部分。

## 实现范围

- `internal/pirpc/runtime.go`：统一来源解析。显式 `PI_TAVERN_PI_RUNTIME` 选择随包运行时并做失败关闭；显式 `PI_TAVERN_PI_BIN` 与旧外部 Pi 发现保留为兼容路径。
- 随包运行时清单校验：schema、OS/arch、RPC 协议/适配版本、Node/Pi 版本、相对路径边界、Node/入口/package.json/许可证/可信扩展哈希、整棵运行时目录树摘要与文件数/总字节数；Windows 上另核对随包 Node 的 `--version`。
- `internal/pirpc/launch.go`：移除 Pi 1.3.0 不支持的 `--sysprompt none`；随包模式显式关闭自动扩展、Skills、提示词模板、MCP 与上下文文件发现；子进程只继承白名单系统变量和专用目录（`data/pi`、`data/pi-home`、`data/pi-tmp`、`data/pi-rpc-cwd`），不继承 `NODE_OPTIONS`、`NODE_PATH`、个人密钥、个人 HOME/APPDATA 或 `PI_CODING_AGENT_DIR`。
- `internal/pirpc/client.go`：状态返回 `source/version/nodeVersion`，公开启动器只显示脱敏名称；关闭先关 stdin 并等待退出，超时回收本实例进程树；stderr 有界保存并过滤桥令牌。
- `internal/agent/engine.go`：显式配置随包运行时后，即使清单损坏也保持 Pi 选择并暴露错误，不静默回落到直连或本机个人 Pi。

## 回归与实测

1. **G0 / 全量测试**：`CGO_ENABLED=0 go test -count=1 ./...` 全部通过。`TestLivePiRPCListModelsAndBridge` 在干净 Pi 1.3.0 参数修复后，使用只含本地假模型的 `PI_CODING_AGENT_DIR` fixture 通过：外部来源返回 `qa/qa-model`；随包来源（`PI_TAVERN_PI_RUNTIME`）返回 `qa/qa-model`，耗时约 2.2s（含首次清单校验与启动）。
2. **单测**：`internal/pirpc/runtime_test.go` 覆盖有效清单、缺文件失败关闭、清单哈希不符、平台不符、目录树不符、启动参数不含 `--sysprompt`、随包环境不继承哨兵/个人密钥/`NODE_OPTIONS`/`NODE_PATH`、PATH 仅随包 Node 目录、stderr 有界；`internal/agent/runtime_selection_test.go` 覆盖显式随包来源不静默回退及显式 `direct` 优先。
3. **打包后的酒馆入口（本机，系统仍安装个人 Pi）**：用 `dist/pi-tavern-dev.exe --web ... --data-dir <隔离目录>`，`PI_TAVERN_PI_RUNTIME` 指向随包树，合成个人 HOME 放扩展/Skill 标记，设置哨兵环境变量。`/api/pi/status` 返回 `available:true, running:true, source:"bundled", version:"1.3.0", nodeVersion:"22.21.0"`；`/api/pi/models` 返回 1 个 `qa/qa-model`，未读取个人 provider profile；个人扩展标记文件未生成；数据目录只出现隔离数据与桥文件。缺运行时和清单不符分别返回 `available:false` 和明确错误，未回落到系统个人 Pi。`effectiveRuntimeMode` 保持 `pi_rpc`。
4. **Windows Sandbox（干净 Windows、断网、无全局 Node/Pi/npm）**：把同一 `pi-tavern-dev.exe` 与随包运行时放进映射只读输入目录，运行时解压到 `C:\PiTavernB1\runtime` 后全部文件标记只读，数据目录为独立可写 `C:\ptdata-b1`，Node/pi 不在 PATH；合成个人 HOME、扩展标记、哨兵环境照常设置。结果：`source:"bundled"`、`version:"1.3.0"`、`nodeVersion:"22.21.0"`、`effectiveRuntimeMode:"pi_rpc"`、模型数 1（`qa/qa-model`）、`personalMarkerLoaded:false`、`runtimeRootReadOnly:true`、`nodeOnPath:false`、`piOnPath:false`。探针关闭了服务进程并回收进程树，报告通过。
5. **浏览器回归**：`scripts/browser-regression.py --binary dist/pi-tavern-dev.exe` 9 项全部 PASS。

## 未验证项与边界

- B1 只做启动与模型枚举链路，未发真实模型生成请求；真实模型验收仍按后续阶段执行。
- 随包运行时的默认发行入口发现、配置迁移、空机器桌面首用与升级/回退属于 B5；当前新来源由显式 `PI_TAVERN_PI_RUNTIME` 启用，旧个人 Pi 兼容路径仍保留。
- G2 的工具权限、回合授权、撤销与跨局隔离属于 B3/B4；本记录只签启动环境隔离与未批准资源不被自动加载这一部分。
- 打包入口正常退出时的进程树回收由 `Client.Close` 实现，B0 已验证关闭 stdin 后随包 Pi 进程退出；本机/Sandbox 探针通过 `taskkill /T` 收尾，未单独把酒馆窗口关闭路径纳入本轮报告。
- 验证用构建 `dist/pi-tavern-dev.exe`（2026-12-20 13:30，SHA-256 前缀 `c2cd367b1f81a061`）。
