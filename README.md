# Pi-Tavern

Pi-Tavern 是一个用 Go 编写的本地 AI 角色扮演客户端，支持浏览器和 Windows 桌面窗口。你可以导入 SillyTavern 角色卡和聊天记录，接着玩原来的故事。模型能翻查旧对话、更新角色状态；你可以从任意一楼分支，试试另一种选择，原来的存档照常保留。

[产品愿景](docs/VISION.md) · [Windows 源码启动](#windows-快速开始) · [第一次玩](docs/QUICKSTART.md) · [界面与配色](#界面与配色) · [开发与调试](#开发与调试) · [反馈问题](https://github.com/KH38mj/Pi-Tavern/issues/new/choose)

![经典界面：左侧切换存档，中间与守灯人林岚对话，右侧查看归潮岛航线、潮汐和随身物品](docs/workbench.svg)

*经典界面可以把交互面板放在右侧，边看地图边聊。上图的航图是演示用面板，不包含在下方的文字卡里。*

**先读一段试试？** 把仓库里的[《雾港 · 灯塔来信》](examples/cards/fog-harbor.json) 拖进酒馆。林岚递来一封盖着明天邮戳的信。海上传来白鹭号的汽笛声，可那艘船七年前就拆了。你要先拆信，还是跟她去看船？两个开场都可以直接读，想接着对话再配置模型。

## 界面与配色

点右上角的「外观」就能切换界面。下面是同一份存档、同一条回复在三套界面里的样子。切换时，没发出去的草稿和正在生成的回复都会保留。

| 磁带未来主义 | 绯红剧场 | 晴空通信 |
| :--- | :--- | :--- |
| [![磁带未来主义：聊天记录下方是橙色磁带进度条](docs/themes/cassette.svg)](docs/themes/cassette.svg) | [![绯红剧场：红黑漫画分镜里显示林岚的回复](docs/themes/crimson.svg)](docs/themes/crimson.svg) | [![晴空通信：在剧情舞台下方逐条阅读对话](docs/themes/sky.svg)](docs/themes/sky.svg) |
| 拖动磁带进度条回看某一楼，再一键回到最新消息。 | 用方向键逐幕翻阅漫画分镜，或切回「全部记录」。 | 从大厅进入剧情模式，想回顾上下文时点「通讯记录」。 |

点击截图看大图。感谢 [@zswzxc](https://github.com/zswzxc) 在 [PR #1](https://github.com/KH38mj/Pi-Tavern/pull/1) 贡献这三套界面。

想保留经典布局、只换颜色？打开「外观 → 自定义配色」，导入 [港湾配色包](examples/palettes/harbor.ptui)，预览深浅两种效果后再安装、启用。也可以[自己做一套配色](docs/PALETTES.md)，给配色起个新名字，填上深浅两种强调色，不用写脚本。

## 核心功能

- **角色卡与存档**：拖入 `.png`、`.json` 或 `.charx` 角色卡，导入或导出 SillyTavern 的 `.jsonl` 聊天记录。支持世界书、预设、正则和交互面板。
- **候选回复与剧情分支**：重新生成后可以切换候选。想改写已有后续剧情的回复，点「从此处分支」，在新存档中继续。
- **历史检索与记忆**：模型可以在长对话里查找之前发生的事。打开「故事上下文」，能查看记忆、角色设定和世界书。
- **变量与回滚**：模型可以在买票时扣掉金币。点「变量 Diff」核对这笔账。中途停止生成，半截回复和这轮暂存的扣款都不会写入存档。
- **老卡状态栏**：支持部分 TavernHelper 和 MVU 接口。回看买票前那一楼，按楼层读取变量的面板会显示扣款前的余额。历史快照只读，依赖改写旧楼数据的脚本可能无法正常运行。详见[兼容范围](docs/qa/LEGACY_MATRIX.md)。
- **阅读与模型设置**：点「排版」调整正文宽度、字号、行距和段距，交互面板可单独调宽。输入框旁可以临时切换思考强度，支持的档位取决于模型和接口。

## Windows 快速开始

目前主要在 **Windows x64** 上开发和测试，暂未提供预编译包。下面用 Go 从源码启动，轻量直连模式不需要安装 Node.js 或 Pi。

### 1. 编译并启动网页模式

安装 [Git](https://git-scm.com/downloads/win) 和 [Go](https://go.dev/dl/)（版本要求见 [go.mod](go.mod)），打开 PowerShell：

```powershell
git clone https://github.com/KH38mj/Pi-Tavern.git
cd Pi-Tavern
$env:CGO_ENABLED = '0'
go build -trimpath -o dist/Pi-Tavern.exe ./cmd/pi-tavern
.\dist\Pi-Tavern.exe --web 127.0.0.1:4329 --data-dir .\data
```

保持终端运行，在浏览器打开 <http://127.0.0.1:4329>。如果使用 GitHub 的 **Download ZIP**，请先解压，在含有 `go.mod` 的目录打开 PowerShell，从第三行开始执行。

### 2. 配置模型，开始对话

1. 点击左下角的齿轮，打开「模型与人设设置」，选择 **「内置轻量直连」**。
2. 按服务商的说明选择协议，填写接口地址与 API 密钥。点「自动拉取模型列表」，选择模型并保存。切换地址或协议后需要重新填写密钥。
3. 拖入一张角色卡，或点 **「灵感」** 开始无卡对话。「灵感」默认是临时会话，想保留这段剧情，离开前点「保存转正」。

### 3. 使用桌面窗口（可选）

在终端按 `Ctrl+C` 停止网页服务。确认已安装 [WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)，然后在同一目录执行：

```powershell
.\dist\Pi-Tavern.exe --data-dir .\data
```

上面两种启动方式共用同一份存档，请勿同时运行。

### 4. 使用 Pi 运行时（可选）

如果希望模型按需查阅玩法规则（Skills），或通过 MCP 调用外部工具，可以切换到 **「Pi 运行时 (RPC)」**。

上面的构建命令只编译酒馆本体。要和日常开发用的 Pi 分开，请按[随包构建说明](docs/RELEASE_MATRIX.md)准备独立运行时，来源选择「仅随包 Pi」。随包 Pi 的文件完整性检查在后台并行进行，打开窗口、查看存档不用等它完成。

若选择「自动」且程序旁没有随包运行时，酒馆可能使用本机已有的 Pi，包括它的配置、密钥和扩展。

## 存档与隐私

- **备份**：按上面的命令启动时，存档放在项目目录下的 `data` 文件夹。退出程序后复制整个文件夹即可备份。里面可能有聊天记录和 API 密钥，请勿直接分享。
- **远程模型**：生成回复所需的角色设定、对话和附件会发送给你选择的服务商。「无痕」只控制这局对话是否保存到本地，不能阻止服务商留存请求。
- **卡片脚本**：默认的「受限沙箱」不允许卡片脚本通过酒馆触发模型请求，但后台脚本仍可修改本局消息、变量和世界书覆盖。开启「完全信任」后，脚本可以自行调用模型并产生费用。
- **扩展与网络**：只启用可信的扩展和 MCP 工具。它们可能读写本机文件，撤回回复不能撤销这些外部操作。网页模式建议保留 `127.0.0.1`，不要直接暴露到公网。

## 开发与调试

Pi-Tavern DevTools 可以让开发者或编程 AI 在独立环境里复现问题，不需要操作日用窗口或提供模型密钥。它会用临时存档、合成角色卡和本地模拟服务跑测试，输出 JSON，结束后清理环境。

按[调试快速入门](docs/devtools/QUICKSTART.md)准备好 Python 和 Edge 后，在仓库根目录运行：

```powershell
python scripts/devtools.py test cafe    # 检查变量从保存到状态栏刷新的全过程
python scripts/devtools.py test all     # 网页版完整调试用例；桌面版加 --desktop
```

[HTTP 接口](docs/devtools/HTTP_API.md) · [机器可读清单](docs/devtools/http-api.json) · [内置界面开发](docs/qa/UI_HOST.md) · [项目架构](docs/ARCHITECTURE.md)

## 反馈与文档

遇到面板空白、按钮无响应或其他兼容问题，欢迎[提交 Issue](https://github.com/KH38mj/Pi-Tavern/issues/new/choose)。请说明使用的是网页还是桌面窗口、复现步骤、预期结果和实际表现。截图前请遮住密钥与私人对话。

[随包构建](docs/RELEASE_MATRIX.md) · [安全说明](docs/SECURITY_MODEL.md) · [Windows 测试记录](docs/qa/B5_WINDOWS_CANDIDATE.md)

## 许可证

Pi-Tavern 的原创部分采用 [MIT 许可证](LICENSE)。第三方组件保留各自的许可条款，SillyTavern 兼容实现的来源与授权范围见[第三方声明](docs/THIRD_PARTY.md)。
