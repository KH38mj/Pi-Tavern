# Pi-Tavern

> **开发入口**：[接手规则](AGENTS.md) · [架构决策](docs/DECISIONS.md) · [任务与验收](docs/IMPLEMENTATION_PLAN.md)。下面介绍当前运行方式；**随包内置 Node + Pi 是下一阶段目标，尚未交付**。

**Pi-Tavern** 是一个专为角色扮演与交互叙事特化的现代工作台（Go + 系统原生 WebView + 纯 Go SQLite），支持 **「🧠 原装本机 Pi (`pi --mode rpc`) 直通内核」** 与 **「⚡ 内置零依赖轻量直连内核」** 双模式无缝切换：
- 在装有 `Pi` (`@earendil-works/pi-coding-agent`) 的机器上，自动挂载本机原装 `Pi` 运行时作为大脑，支持同步供应商分组模型与图片输入；联网工具取决于已安装且获准的扩展。启动参数排除 `bash / edit / write` 等工具，**不等于操作系统沙箱**；
- 在未安装 `Pi` 的机器上，单个可执行文件开箱即用，无需安装 Node.js，双击即可毫秒级加载数百张 SillyTavern 全时代角色卡。

---

## 核心特性

- **双推理内核无缝切换（`internal/pirpc` + `internal/agent`）**：
  - **🧠 原装本机 Pi (RPC) 模式（默认自动发现）**：后台静默拉起 `pi --mode rpc`，通过临时 `-e` 桥接扩展挂载酒馆 `card_lore`、`update_vars`、`memory_store`、`recall_history` 和预设代理 `preset_tool`，可复用本机 Pi 的模型分组与扩展。
  - **⚡ 内置轻量直连模式**：原生支持 **OpenAI `/v1/chat/completions`**、**OpenAI `/v1/responses`** 与 **Google Gemini `/v1beta`** 流式接口，单文件独立运行。
- **⚡ 灵感模式 & 角色卡无痕试玩（`internal/store/ephemeral.go`）**：
  - **无卡灵感随手聊（`Alt+N`）**：无需选卡即可开启纯内存临时对话（支持可折叠本局临时设定），随口点名原作角色即可联网考据开演，满意可一键 **「📌 保存转正」** 归档。
  - **角色卡无痕试玩**：对任意角色卡开启内存态试玩局（完整加载世界书、EJS 与状态栏，自动锁定长期记忆只读防串味），关闭即焚不留垃圾存档。
- **📖 记忆长卷 · 酒馆版 Magic Context（`internal/store/chapters.go`）**：
  - **满步长整章冰封归档**：保留最近热窗口原文保文风，旧楼层按步长提炼为 `<archived_story_chapters>` 钉死在固定前缀，连续 20 轮不破坏上游 KV 前缀缓存，随删楼/分支自动裁剪对齐。
  - **毫秒级远古原文闪回**：内置纯 Go CJK 双字 N-gram + BM25 检索器与 `recall_history` 工具，动态捞取百楼前关键原话挂入请求末尾。
- **🌍 全时代酒馆资产与在线世界书工作台（`internal/card` + `internal/lorevm`）**：
  - 并发秒扫 CCv3 (`ccv3`)、CCv2 (`chara`)、V1 JSON、`.charx` 及外置世界书；右侧「设定与世界书」支持蓝灯/绿灯/禁用一键切换与会话级词条无损编辑（不改动磁盘原 `.png` 卡文件）。
  - 内置 `goja` ES6 沙盒与 `Vue + Zod + YAML + SillyTavern/TavernHelper` 完整前端桥，原生驱动 `[InitVar]`、EJS 模板、`<UpdateVariable>` 及右侧独立 HTML 状态栏画布实时双向同步。

---

## 快速开始

### 1. 直接运行
- **桌面模式（Windows）**：双击 `bin/pi-tavern.exe`（`-H=windowsgui` 无控制台黑框）直接启动；
- **服务端 / 浏览器模式**：`./bin/pi-tavern-server -web 127.0.0.1:4329 -data-dir ./data`。

### 2. 从源码构建（Go 版本见 `go.mod`，零 CGO；JS 语法检查另需 Node.js）
```bash
# 校验前端脚本语法与全量 Go 单元测试
node --check internal/webui/static/app.js
CGO_ENABLED=0 go test -count=1 ./...

# 构建 Windows 桌面版与无头服务端双二进制
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/build-windows-gui.ps1

# Linux / macOS 构建
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/pi-tavern ./cmd/pi-tavern
```

---

## 数据与隐私隔离说明
酒馆 SQLite 数据库（`pi-tavern.db`）、RPC 工作目录等使用酒馆数据目录，可由 `--data-dir` 指定。外部 Pi 仍可能使用个人配置、凭证和扩展；不要把独立数据目录当作对外部进程的隔离。仓库已忽略 `data/`，自定义数据目录需自行排除。
