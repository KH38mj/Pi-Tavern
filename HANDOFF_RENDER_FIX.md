# Pi-Tavern 交接简报（历史：待修复渲染问题）

> 本文是早期记录，最新基线、已修复问题和接下来任务见 [HANDOFF_2026-12-16.md](HANDOFF_2026-12-16.md)。

## 1. 仓库与当前状态
- **本地路径**：`D:\Pi-Tavern`
- **GitHub 私有库**：`KH38mj/Pi-Tavern`（`main` 分支最新提交：`bccbbc8`）
- **已完成并验收的模块**：
  - 原装本机 Pi RPC 内核接入（`internal/pirpc/`、`internal/agent/pi_rpc_runner.go`）
  - 多主控人设库与会话独立绑定（`internal/store/personas_worldbooks_jsonl.go`）
  - 外置独立世界书挂载（`internal/card/parser.go`、全局/本局双模式）
  - 输入框多模态贴图识图（`Ctrl+V` / `🖼️` 按钮，Pi RPC 与直连双通道）
  - SillyTavern `.jsonl` 聊天记录无损导入/导出
  - 老酒馆预设 `100001` 槽位与前后三明治拓扑还原、确定性 `{{random}}`、双通道正则剥离

## 2. 当前待修复的问题（前端渲染）
- **现象**：聊天框渲染角色回复及预设正则处理后的内容时，自带 `<style>...</style>`（如 `.thinking-description` 滚动条美化样式）与折叠 HTML 块未能作为隔离样式/HTML 正常渲染，而是直接以纯文本源码形式裸露在聊天气泡内；同屏上方还有 `👾 变量更新 -` 折叠块。
- **重点排查文件**：
  - `D:\Pi-Tavern\internal\webui\static\app.js`（消息气泡渲染、Markdown/HTML 清洗、预设正则替换逻辑）
  - `D:\Pi-Tavern\internal\webui\static\styles.css`
- **编译与验收脚本**：
  - `scripts/build-windows-gui.ps1`（产物：`bin\pi-tavern.exe`、`bin\pi-tavern-server.exe`）
  - `CGO_ENABLED=0 go test -count=1 ./...`
