# 老卡兼容回归（COMP-1～4）

Windows x64，应用代码 `48050f9`，测试补至 `2821117`。本机独立构建 SHA-256 前缀 `d5fbbd4d8ae8`。只用合成卡、隔离配置和回环模型服务；不是对任意原卡的兼容承诺，也不替代 B5。

## 如何重跑

按 [DevTools](../devtools/QUICKSTART.md) 准备 Python 和浏览器。PowerShell 在仓库根执行：

```powershell
$env:CGO_ENABLED='0'
New-Item -Type Directory -Force dist/comp | Out-Null
$exe='dist/comp/verify.exe'
go build -ldflags='-H windowsgui' -o $exe ./cmd/pi-tavern
if ($LASTEXITCODE) { throw 'build failed' }
python scripts/browser-regression.py --binary $exe
if ($LASTEXITCODE) { throw 'browser regression failed' }
foreach ($suite in 'legacy-layout','bridge-policy','ui-builtins','ui-stale') {
    python "scripts/test-$suite.py" --binary $exe
    if ($LASTEXITCODE) { throw $suite }
    python "scripts/test-$suite.py" --binary $exe --desktop
    if ($LASTEXITCODE) { throw $suite }
}
```

另按[门禁](../ACCEPTANCE.md)在隔离配置下执行 Go 全量，带 `PI_TAVERN_PI_RUNTIME` 指向已验证的随包树。本轮 174 个顶层测试通过，四项外部 Pi 专项在另一套隔离环境补跑通过（扩展交互、动态模型、取消销毁、档位拒绝）。

## 结果与边界

- **COMP-1** `3df1205`、`da4062e`、`6b79ddd`。浏览器 31 项通过，包括多视图同步、手改与脚本写的事件顺序、迟到写拒绝、重开和指定候选（123/136）读取。服务端 `TestPiEntryToolStagingFailureAndConflict`、`TestCancelledTurnStaleHandlerCannotWriteIntoNextTurn` 验提交和失败隔离。`chat` 写入与无参兼容调用仍用实时变量；消息、候选快照只读，显式消息写入不能降级为整局写入。`Mvu.parseMessage` / `replaceCurrentMvuData` 不提供消息写入。EJS 旧读别名不是独立的消息存储。
- **COMP-2** `a6e78c7`、`eff85eb`。Edge 与桌面各四布局通过，1440×900，合成短局 + 602 楼长局，含自适应高度、横竖图比例/放大、悬浮按钮真实指针、CSS、历史唤醒与回收。桌面测试保留原生缩放，不能把 CDP 强制设为 1 导致的指针错位当作卡片错误。
- **COMP-3** `06a761b`、`3dd4208`、`c91b665`。[提示词矩阵](PROMPT_MATRIX.md)的旧正则差异保留。另实跑 `TestRealPiFinalModelPayloadMatchesFrozenDirectContext`、`TestBundledPiPresetPayloadSamplingAndToolProxy`、`TestBundledPiGeminiPresetSamplingPayload`，核对实际模型服务请求、工具结果、预设切换、注入次序和采样。设置钩子不是两路都执行，未执行脚本见兼容报告。
- **COMP-4** `e6f548c`、`48050f9`、`28e8430`、`2821117`。Edge 与桌面均通过桥策略、四内置专项、四界面跨局流测试。最初无空格管道命令多产生一次请求，未知类型进入审计；统一解析后受限模式 0，明确完全信任正对照 5，撤权和跨局延时 0，手动发送 1。脚本宿主保留本局消息、变量和世界书覆盖；内嵌控件可写本局变量但不能改世界书。无来源授权的过期帧不能向新会话写入。这里验证的是浏览器桥，不保证已送达服务器的请求可撤回。Edge 阻断 HTTPS，缺失第三方脚本时合成面板仍能用内置 Three/OrbitControls 展示降级内容；这不是整机断网测试。

## 消息持久化评审结论

[原始只读审查](MESSAGE_SCOPE_REVIEW.md)针对 `9086ef1`，结论以本轮复测为准。未来若开放消息写入，选独立表与事件，键为本会话、稳定楼层和候选身份，不把候选下标复用为永久身份。未写时只读对应已提交快照，独立写不回灌 chat 或修改恢复快照。候选切换只选对应值；分支只复制截止点前的独立状态，回滚按目标作用域记事件，删楼同事务清理；正式局重启持久，无痕只存内存、转正原子复制。尚未实现该库；须另审并发版本、撤权和迁移，不能把内存模拟计作持久化。
