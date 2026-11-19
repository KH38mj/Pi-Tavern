# Pi-Tavern

**Pi-Tavern** 是一个零外部运行时依赖、单可执行文件分发的现代 Agent 角色卡工作台（Go + MyGo 原生系统 WebView + 纯 Go SQLite）。无需安装 Node.js、无需 `npm install`，双击单个可执行文件即可毫秒级加载数百张 SillyTavern 全时代角色卡，并以 **Codex Desktop / Claude Code Desktop** 三栏工作台范式运行流式叙事、按需世界书检索、MVU/EJS 动态状态脚本与独立 HTML 前端画布。

---

## 核心特性

- **单二进制双形态（零依赖分发）**：
  - **桌面模式**：双击 `pi-tavern.exe`（`-H=windowsgui` 无黑框）秒开系统原生 WebView 窗口，支持原生系统文件夹/多文件选择框与全窗口任意位置拖拽（Drag & Drop）导卡，自动发现本机已有 SillyTavern 卡库。
  - **服务端 / NAS 无头模式**：`pi-tavern-server --web 0.0.0.0:4329 --data-dir ./data` 一键变身局域网/远程 Web 服务。
- **全时代酒馆资产毫秒级引擎（`internal/card`）**：
  - 原生并发扫描并解析 CCv3 (`ccv3`)、CCv2 (`chara`)、V1 裸 JSON、`.charx` 归档，通过 `f.Seek` 跳过 PNG 像素区直接读取元数据块（实测 855 文件冷扫仅需 ~240ms，SQLite 热读 ~1ms）。
  - 自动关联同目录及 `../worlds/` 下的外置独立世界书 `.json`，支持导入 SillyTavern 写作预设 `.json`。
- **98% 前缀缓存守护 + 三协议自适应流式内核（`internal/agent`）**：
  - 原生支持 **OpenAI `/v1/chat/completions`**、**OpenAI `/v1/responses` 自动桥接**（兼容 `gpt-6*` 函数工具）与 **Google Gemini `/v1beta`** 流式接口，一键拉取上游模型列表。
  - 静态顶层缓存锁（常驻世界书超长自动分流索引，彻底杜绝 40 万 Token 爆炸），内置 `card_lore`（按需世界书检索）、`update_vars`（结构化状态更新）、`memory_store`（跨回合长期记忆）多跳工具循环，并以单行可折叠胶囊呈现调用轨迹。
- **重度游戏卡 EJS + MVU 原生沙盒（`internal/lorevm`）**：
  - 内置纯 Go `goja` ES6 虚拟机（带 200ms 熔断保护）：自动解析世界书 `[InitVar]`（YAML / JSON）初始化 `stat_data`，动态求值 `<%_ ... _%>` EJS 世界书模板，自动结算 `<UpdateVariable>_.set(...)</UpdateVariable>` 脚本变更。
  - 右栏独立沙盒画布承载卡片 `regex_scripts` 渲染出的完整 HTML 终端/状态面板，内置 `getVariables / insertOrAssignVariables / triggerSlash` 双向桥接，与 **变量 Diff** 视图实时联动。
- **完备的对话微操**：
  - 支持任意楼层 **内联编辑**、**删除**、**从此处分叉平行世界线（Fork Thread）**，以及重新生成保留多候选版本的 **左右翻页切换（Swipe `< 1 / N >`）**。

---

## 快速开始

### 1. 直接运行发行版
前往 [Releases](../../releases) 下载对应系统的压缩包：
- **Windows**：解压双击 `pi-tavern.exe` 即可打开桌面工作台；
- **macOS / Linux**：解压运行 `./pi-tavern`，或加 `--web 127.0.0.1:4329` 在浏览器中访问。

### 2. 从源码构建（仅需 Go 1.24+，零 CGO）
```bash
# 运行全部单元测试
CGO_ENABLED=0 go test -v ./...

# 构建无控制台窗口的 Windows 桌面版与命令行服务端版
pwsh ./scripts/build-windows-gui.ps1

# Linux / macOS 构建
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/pi-tavern ./cmd/pi-tavern
```

---

## 数据隔离说明
所有运行时数据库（`pi-tavern.db`）、API 密钥配置（前端只写不回显）与拖拽导入的角色卡均存放在本地 `data/` 目录（可通过 `--data-dir` 指定），已被 `.gitignore` 严格排除，不会混入任何代码提交。
