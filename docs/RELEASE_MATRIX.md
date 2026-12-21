# 发布矩阵与构建入口（B5 草稿，非发布授权）

本页记录当前可验证的构建/分发范围，不代表已推送 tag 或对外发包。所有发布、签名与生产切换仍需单独授权。

| 平台 | 状态 | 证据 |
|---|---|---|
| Windows x64（`windows-x64`） | 已生成本地未签名 RC4；随包 Node 22.21.0 + Pi 1.3.0 | [候选复核](qa/B5_WINDOWS_CANDIDATE.md)：全量 Go、13 项浏览器及 3 项设置回归、并行工具、存档复验及两小时桌面长稳通过；断网沙箱、真实模型与重卡重启为旧版 RC2 证据 |
| Windows arm64 | 未验证 | 仅代码可编译路径，没有随包运行时清单/产物证据 |
| Linux / macOS | 未验证 | 未打包运行时，未做平台门禁；当前文档不承诺产物 |

## 构建

1. Go 应用：`CGO_ENABLED=0 go build -o dist/pi-tavern-dev.exe ./cmd/pi-tavern`。
2. 随包运行时：以已审查的输入执行 `python scripts/runtime/assemble_runtime.py --node-exe "$NODE_EXE" --pi-package-dir "$PI_PACKAGE_DIR"`，生成 `dist/runtime/windows-x64/pi-1.3.0-node-22.21.0/` 与 `manifest.json`（锁定 Node/Pi 版本、文件哈希、目录树摘要）。
3. 分发布局：应用 exe 与 `runtime/` 同级；运行时根按 `<exeDir>/runtime/<os>-<arch>/<version>/` 放置，当前版本用 `runtime/active.txt` 指向相对版本目录；无指针时只允许存在一个版本目录。
4. Git 忽略 `dist/`；不提交运行时二进制、缓存、个人配置或密钥。

## 便携候选（Windows x64）

在仓库根目录、已装配固定 B0 树的环境运行。`--out` 必须是一个新目录。脚本检查固定输入 manifest 和整树，构建时下载并核验 Node 许可；离线可加 `--node-license` 指向官方 22.21.0 LICENSE 文件。输入变化需先复核，不能为绕过校验直接更改摘要。

```powershell
python -m unittest discover -s scripts/runtime -p 'test_*.py'
python scripts/runtime/package_windows.py --out dist/B5-local
Expand-Archive -LiteralPath dist/B5-local/Pi-Tavern-windows-x64.zip -DestinationPath dist/B5-local/app
$exe = 'dist/B5-local/app/Pi-Tavern.exe'
$runtime = 'dist/B5-local/app/runtime/windows-x64/pi-1.3.0-node-22.21.0'
python scripts/browser-regression.py --binary $exe
python scripts/browser-settings-models-regression.py --binary $exe --runtime $runtime
python scripts/runtime/rollback_drill.py --binary $exe --runtime $runtime
python scripts/desktop_soak.py --binary $exe --mode pi_rpc --duration 7200 --out dist/B5-local/desktop-2h
```

浏览器与桌面测试需要 Edge、WebView2、Python、`websocket-client` 和 `psutil`，使用独立配置与合成上游。使用方法与更新回退见[随包说明](WINDOWS_PORTABLE.md)。升级演练只在同卷临时目录建立硬链接。不要指向用户数据。

## 验证入口

- 全量：`CGO_ENABLED=0 go test -count=1 ./...`
- 浏览器回归：`PYTHONIOENCODING=utf-8 python scripts/browser-regression.py --binary dist/pi-tavern-dev.exe`
- 升级/回退/损坏演练：`python scripts/runtime/rollback_drill.py`
- 运行时装配/探测：`python scripts/runtime/probe_runtime.py`（参数见脚本帮助）

## 当前未签风险

- 只验证 Windows x64；其他平台没有产物证据。
- 未做代码签名、来源证明/签名清单、安装器/自动更新器；`manifest.json` 可与文件一同被篡改，当前只解决损坏/误配 fail-closed，不解决可信来源。
- RC2 已复测 WebView2 机器登记错位时的受限恢复；系统仍须有完整的可信 WebView2 组件，不会自动安装。
- 真实模型、重卡、桌面长稳和高刷以[本次记录](qa/B5_WINDOWS_CANDIDATE.md)为准，旧版结果不能代签。
