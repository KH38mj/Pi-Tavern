# B0 运行时探针报告（本机受控隔离）

- 基线：`22ca177e6ed78677c4968363003b5635623e3b08`
- 日期：2026-12-20
- 平台：Windows AMD64；Go 1.27.3；Python 3.14.0；psutil 7.2.2
- 结论：**本机受控隔离环境下通过**。独立打包的 Node 22.21.0 + Pi 1.3.0 运行时在含空格与中文的新解压路径中完成了真实 RPC 握手、合成模型枚举和随包说明扩展发现；5 次独立启动全部通过。
- 尚未验证的部分见文末；**不能把本次结果写成干净 Windows 机器、真正断网或 Go 可执行文件集成通过**。

## 固定输入与可重复装配

输入为本机已有、版本固定的官方 Node 安装与 npm 安装的 Pi 包。本轮没有从外部注册表重新下载；发布前仍应从官方归档重建并复核哈希。

| 输入/产品 | 版本 | 字节数 | SHA-256 |
|---|---|---|---|
| Node.js `node.exe` | 22.21.0 | 85,766,656 | `47cd67453da180a39cdf5daedb89862667b8e627e60c116607874633450cd30d` |
| Pi CLI 入口 `pi/dist/bundle/cli.js` | 1.3.0 | 见 manifest | `e79626f2dd6f94aa45d30f3fa63cd84319a6eefcd150b353cfaf274366926774` |
| 随包探针扩展 `extensions/b0_probe_extension.ts` | — | 557 | `355583b301dde08e8bd40f95892ff015e1adc9c49951d5351bd306c52563d1aa` |
| 整个运行时树（除 `manifest.json`） | — | 197,199,444 | `29bbb8555c65b8976ef88b0c1297be17e0cd2fb590b6180249120dd7f1d86aec`（15,009 文件） |
| `manifest.json` | schema 1 | — | `30b218fbb92dd83086053da3d9d61dbd17817f8712c8537503280e3652f3d7c9` |

- **两次独立装配**到不同目录，生成的 `manifest.json` 逐字节相同；两次得到相同的运行时树摘要。
- `licenses.json` 列出 **119** 个组件，SPDX/许可证字段未知的组件为 0 个；118 个第三方包中有 12 个未随包提供独立许可证文件。
- **待补齐的许可证事项**：Pi 根 `LICENSE` 正文已放入 `pi/LICENSE`（来自官方仓库 MIT 文本）；本地 Node 安装输入没有附带 `LICENSE` 文件，`licenses.json` 已标注，正式分发前必须补齐官方 Node.js LICENSE。`manifest` 仅提供完整性校验，尚未签名，不能证明来源真实性。
- 装配输出在 `.gitignore` 已排除的 `dist/runtime/windows-x64/pi-1.3.0-node-22.21.0/`。本机一次完整装配约 106 秒（15,009 个文件），该时间不是启动延迟。

## 重现命令

```powershell
# 仅新增/改装忽略的 dist 产物；不会写入 Node/Pi 输入目录或个人 Pi 配置
python scripts/runtime/assemble_runtime.py `
  --node-exe "<固定版本 Node 22.21.0 的 node.exe>" `
  --pi-package-dir "<固定版本 @earendil-works/pi-coding-agent 1.3.0 包目录>" `
  --out dist/runtime/windows-x64/pi-1.3.0-node-22.21.0

python scripts/runtime/assemble_runtime.py --verify dist/runtime/windows-x64/pi-1.3.0-node-22.21.0

python scripts/runtime/probe_runtime.py `
  --runtime dist/runtime/windows-x64/pi-1.3.0-node-22.21.0 `
  --runs 5 --idle-seconds 60 `
  --report dist/runtime/b0-probe-report.json

python -m unittest discover -s scripts/runtime -p "test_*.py" -v
```

脚本回归：单元测试 3 项通过（摘要忽略 manifest、检测篡改与路径逃逸、计时汇总/许可证解析）；`py_compile` 通过。原始 JSON 报告含临时目录路径，只保留在忽略的 `dist/runtime/`，未提交。

## 探针做法

- 脚本先把运行时树与现有 Go 可执行文件打包为一个 zip，再解压到全新临时目录中名称含**中文和空格**的子目录，验证解压后的 `manifest.json` 与完整树摘要。
- 子进程环境只保留隔离的 `HOME`、`USERPROFILE`、`TEMP/TMP`、`PI_CODING_AGENT_DIR`、系统必需变量和 `PATH`。`PATH` 中只有哨兵目录（`node.exe` 是系统 `where.exe` 的副本，`pi.cmd` 为立即退出的文本），不包含真实 Node/Pi/个人工具目录。
- `PI_CODING_AGENT_DIR` 是全新空目录，仅放一份合成 `models.json`：`pt-qa/probe` → `http://127.0.0.1:1/v1`，凭证是 `fixture-only`。**没有发送 `/chat/completions`、prompt、联网请求或任何真实模型调用。**
- 使用随包执行的参数：`node/node.exe pi/dist/bundle/cli.js --mode rpc --no-session --no-builtin-tools --no-context-files --no-skills -e extensions/b0_probe_extension.ts`。按既有证据未使用 Pi 1.3.0 不接受的 `--sysprompt none`；该参数修复属于 B1。
- 发送 `get_state`、`get_available_models`、`get_commands` 并逐条按 `id` 校验响应；检查实际运行进程路径为解压目录内的随包 `node/node.exe`、命令行入口为解压目录内的随包 CLI。

## 通过证据

全部 5 次独立启动都满足：

1. `get_state` 返回合成 `pt-qa/probe`。
2. `get_available_models` 包含合成模型，无错误。
3. `get_commands` 包含扩展命令 `b0-probe`，`source` 为 `extension`，来源路径指向解压目录内随包扩展。
4. 运行中进程镜像确认为解压目录内 `node/node.exe`，CLI 入口确认在解压运行时内。
5. 关闭 stdin 后 exit code 0，无强制结束，无残留子进程，stderr 为 0 字节，临时目录已删除。
6. 两次装配结果一致；篡改测试证明完整树摘要会拒绝多出或被改动的文件，路径逃逸会单独被拒绝。

## 体积对照（实测字节）

| 项目 | 字节 | MiB（1 MiB=1,048,576 B） |
|---|---:|---:|
| 现有 Go 单文件 `dist/pi-tavern-dev.exe`（2026-12-20 11:37，SHA-256 前缀 `f4f3b11f...`） | 48,807,424 | 46.55 |
| 仅应用更新包（该 exe 单独压缩 zip） | 31,197,964 | 29.75 |
| 运行时目录解压大小（15,009 文件） | 197,199,444 | 188.06 |
| 仅运行时压缩 zip | 64,954,073 | 61.95 |
| 完整包压缩 zip（Go exe + 运行时） | 96,392,183 | 91.93 |
| 完整包解压大小（Go exe + 运行时） | 246,006,868 | 234.61 |

压缩为 ZIP deflate level 6。相对仅应用更新包（31.20 MB），完整分发压缩包（96.39 MB）约多 **65.19 MB** 下载；完整包压缩后约为仅应用更新包的 **3.09 倍**。当前运行时里面是完整 npm 包（含 15,009 个文件、文档/样例/源码映射等），未做裁剪；本轮不据此擅自决定安装方式或裁剪策略。

## 启动、内存与退出（原始测量）

启动计时从 `Popen` 到对应 `id` 的 RPC response 被主线程读到。首次运行指本次探针刚解压后的第一次进程启动（**操作系统文件缓存未清空，不等于冷盘启动**）；重启是同一解压目录上重新启动一个新进程，共 5 次独立进程。

| 次序 | 类型 | spawn→get_state (ms) | spawn→models (ms) | spawn→commands (ms) | 就绪时私有字节（进程树） | 退出 (ms) |
|---:|---|---:|---:|---:|---:|---:|
| 1 | first | 1,144.52 | 1,144.77 | 1,144.84 | 128,671,744 | 34.97 |
| 2 | restart | 455.99 | 456.22 | 456.32 | 97,288,192 | 12.84 |
| 3 | restart | 357.14 | 357.42 | 357.50 | 97,288,192 | 12.68 |
| 4 | restart | 356.95 | 357.21 | 357.27 | 96,477,184 | 12.39 |
| 5 | restart | 356.37 | 356.70 | 356.75 | 97,001,472 | 13.81 |

- 重启（n=4）：spawn→models 中位数 **357.315 ms**，最大 **456.22 ms**（P95 不可由 n=4 给出）；spawn→get_state 中位数 357.045 ms、最大 455.99 ms；commands 中位数 357.385 ms、最大 456.32 ms。
- 退出：全部 exit code 0、无强制 kill、无残留子进程。首次关闭 stdin→退出 34.97 ms，重启中位数 12.76 ms。
- 进程树计数为 2：`node.exe` 和其 `conhost.exe` 子进程（`CREATE_NO_WINDOW` 下实测仍出现），以下内存为两者求和，不是纯 JS 堆。
- 首次运行就绪后私有内存 **128,671,744 B（122.71 MiB）**、峰值工作集（各进程 `PeakWorkingSetSize` 求和）**124,239,872 B（118.48 MiB）**；空闲 60 秒后私有内存 **88,133,632 B（84.05 MiB）**、峰值工作集 124,440,576 B（118.68 MiB）、RSS 合计 94,101,504 B（89.74 MiB）。
- 重启就绪时私有内存约 96.5–97.3 MB（92.0–92.8 MiB），峰值工作集约 89.97–93.42 MB。
- 探针期间没有真实模型提示与联网工具调用；常驻内存按空载 RPC 运行时测量。

## 未通过/未验证项与下一步

- **干净 Windows x64 物理机/虚拟机未验**：本机仍有全局 Node、Pi、npm；探针通过空 HOME、独立 `PI_CODING_AGENT_DIR`、哨兵 `PATH` 和绝对路径阻断使用个人运行时，但不能证明完全未安装 Node/Pi 的机器。需要一台干净 Windows x64 环境（可用 Windows Sandbox/新 VM）复跑同一探针。
- **真正断网未验**：没有脱网或防火墙阻断，仅确认脚本只发送本地 RPC 控制命令、模型 fixture 指向回环地址且无 prompt；不能宣称离线网络行为已实测。
- **完整打包后的酒馆 exe 未验**：本轮仅验证随包 Node + Pi RPC，未将 Go 启动器接到新运行时；`/api/pi/status`、`/api/pi/models` 属 B1。
- **干净 CLI 参数问题仍保留**：现有 `ensureProcessLocked` 的 `--sysprompt none` 在干净 Pi 1.3.0 报 `Error: Unknown option: --sysprompt`，B0 探针没有改产品或假装该问题已解决，B1 负责修复并回归。
- **许可证/签名**：补齐官方 Node LICENSE；正式发布需来源签名或独立可信校验，不能只依赖可写目录内哈希。
- 门禁结论：G0 文档/脚本检查通过；G1 的“本机隔离探针”通过，但 G1 的干净机与真正断网子项未验，因此 B0 只能标为“本机受控隔离通过，干净机待验”。下一步 B1 前建议先补干净机；运行时体积（额外约 65 MB 下载、15,009 文件）是否接受由主人/发布决策确认，可另开任务裁剪不需要的文档与开发文件，不在 B0 越权处理。
