# 发布矩阵与构建入口（B5 草稿，非发布授权）

本页记录当前可验证的构建/分发范围，不代表已推送 tag 或对外发包。所有发布、签名与生产切换仍需单独授权。

| 平台 | 状态 | 证据 |
|---|---|---|
| Windows x64（`windows-x64`） | 可达 RC 候选；随包 Node 22.21.0 + Pi 1.3.0 | B0/B1 探针、Windows Sandbox 干净机/断网/只读运行时、B5 默认自动发现 Sandbox 首用、升级/回退演练、全量 Go 与 9 项浏览器回归 |
| Windows arm64 | 未验证 | 仅代码可编译路径，没有随包运行时清单/产物证据 |
| Linux / macOS | 未验证 | 未打包运行时，未做平台门禁；当前文档不承诺产物 |

## 构建

1. Go 应用：`CGO_ENABLED=0 go build -o dist/pi-tavern-dev.exe ./cmd/pi-tavern`。
2. 随包运行时：`python scripts/runtime/assemble_runtime.py` 生成 `dist/runtime/windows-x64/pi-1.3.0-node-22.21.0/` 与 `manifest.json`（锁定 Node/Pi 版本、文件哈希、目录树摘要）。
3. 分发布局：应用 exe 与 `runtime/` 同级；运行时根按 `<exeDir>/runtime/<os>-<arch>/<version>/` 放置，当前版本用 `runtime/active.txt` 指向相对版本目录；无指针时只允许存在一个版本目录。
4. Git 忽略 `dist/`；不提交运行时二进制、缓存、个人配置或密钥。

## 验证入口

- 全量：`CGO_ENABLED=0 go test -count=1 ./...`
- 浏览器回归：`PYTHONIOENCODING=utf-8 python scripts/browser-regression.py --binary dist/pi-tavern-dev.exe`
- 升级/回退/损坏演练：`python scripts/runtime/rollback_drill.py`
- 运行时装配/探测：`python scripts/runtime/probe_runtime.py`（参数见脚本帮助）

## 当前未签风险

- 只验证 Windows x64；其他平台没有产物证据。
- 未做代码签名、来源证明/签名清单、安装器/自动更新器；`manifest.json` 可与文件一同被篡改，当前只解决损坏/误配 fail-closed，不解决可信来源。
- 未在真实干净机做桌面 WebView 首用填 API 全流程；Sandbox 首用验的是 Web 入口与随包运行时发现。
- G5 真实模型固定样本、多卡重启复核、2 小时桌面 soak 与真机高刷复测未闭环；无独立复核结论。
