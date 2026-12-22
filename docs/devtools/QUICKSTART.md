# 在隔离环境调试 Pi-Tavern

从仓库根目录运行。Windows x64，64 位 Python 3.11+、Go（版本见 `go.mod`）、Edge 和桌面 WebView2。Python 依赖是 `websocket-client` 和 `psutil`（不要装名字相近的 `websocket`）。不需要 Node、个人 Pi、模型账号、浏览器扩展或桌面点按。首次构建需要本机已有 Go 依赖或能下载依赖。

## 跑一次，然后自动退出

```powershell
python scripts/check_http_api.py
python scripts/devtools.py test all
python scripts/devtools.py test all --desktop
```

`test` 默认构建当前工作区到新临时目录；`--desktop` 使用实际桌面进程而非无头 Edge。已有**可信的新构建**时可在 `test` 或 `start` 后加 `--binary <exe路径>`。`test` 每次独立开局，结束也不会改变 `start` 的现场。**改完程序重新编译**，不要复用旧二进制。

| `test` 参数 | 断言与排查入口 |
|---|---|
| `http` | [HTTP 合同及正负示例](HTTP_API.md)，合成上游先成功再中途报错，核对 SSE、实际落库角色、变量事件、审计。负例必须出现 `delta → error → [DONE]`，且没有助手楼。|
| `cafe` | 实际编辑器把余额 118 改为 125；逐段确认事件和可见值，历史快照保持 100、118。|
| `swipes` | 三候选，选中 B，核对当前候选序号、个数与 DOM 正文。|
| `long` | 602 楼，末楼可读、挂载少于 100 行；这不是高刷基准。|
| `themes` | 经典深浅、磁带、绯红、晴空，进剧情，检查横向溢出与面板连接。|
| `all` | 依次执行上面五组，不代替 [G0–G5](../ACCEPTANCE.md)。|

## 保留现场，分步诊断

以下每行是独立进程。每份工作树只保留一个现场。`start --desktop` 可在桌面复现同一路径。

```powershell
python scripts/devtools.py start
python scripts/devtools.py status
python scripts/devtools.py fixture cafe
python scripts/devtools.py inspect hud
python scripts/devtools.py exercise hud
python scripts/devtools.py theme sky
python scripts/devtools.py inspect
python scripts/devtools.py screenshot
python scripts/devtools.py errors
python scripts/devtools.py network
python scripts/devtools.py stop
python scripts/devtools.py status
```

- `fixture cafe|swipes|long` 每次新建合成局。`theme dark|light|cassette|crimson|sky` 打开阅读视图。`inspect` 的 `floors` 是楼层统计和**已挂载**行，非全量历史；`layout`、`iframes`、`performance` 包含视口、尺寸、DOM 和可用的 JS 堆样本。
- 输出为一行 JSON。0 是命令成功，1 是检查失败或运行错误，2 是参数错误（帮助在 stderr）。`status` / `stop` 的 `running:false` 表示无现场，重复停止安全。`errors` 与 `network` 累计本次连接以来的异常和请求分类，有错误时非零，不回显消息、URL 或报文。`screenshot` 仅在明确请求时写 PNG 到 `dist/ptdev/`；截图可含整个页面，**不要提交**。
- `inspect hud` 仅读取，不声称发生过新事件。`exercise hud` 仅对当前 `cafe` 场景执行写入，每次加 7。`stages` 区分后端已提交、同级哨兵收到广播、面板收到同步与 MVU 事件、可见 DOM 与 rAF 后数值。哨兵是派发的旁证，不是宿主内部调用追踪；rAF 不是像素合成证明。缺失点看 `missing_observation_points`。楼层和候选索引从 0 开始，`null` 表示无观测值；会话变化不应篡改历史值。非咖啡店没有哨兵。
- 定位异常：先看 `status` → `errors` / `network` → `inspect` → `inspect hud`。后端值正确但兄弟帧未收到，先查 `app.js` 的同步路径；收到而面板没收到，查 `sandbox-bridge.js` 和面板生命周期；事件到了可见值没变，查绑定与布局。详见[场景及断言](../../scripts/ptdev/fixtures.py)。

## 做一次红绿对照

只在一次性干净副本里，将 `internal/webui/static/index.html` 的 `id="btnApplyVars"` 临时替换成 `id="brokenApplyVars"`。`python scripts/devtools.py test cafe` 应失败。只还原刚才那处修改，再跑同一命令应通过。不要用 Git 清掉其他人的修改。验收工具本身：

```powershell
python scripts/test_http_api.py
python -m unittest discover -s scripts/ptdev
python scripts/test_devtools.py
```

最后一条检查失败开局、重复启动、截图、停止和进程及临时目录清理；需要先停止本工作树的现场。业务变化仍须跑全量 Go 和对应浏览器回归。

## 隔离范围

- CLI 自建回环 HTTP 服务、合成模型、独立 `--data-dir`、Pi 配置和 Edge/WebView2 用户目录；通过本次监听进程和目标地址校验 CDP。桌面先用同一 exe 的 Web 模式保存模拟上游设置，然后关闭该进程再打开桌面。不会连接已有酒馆，不提供通用 JS、任意 CDP 或文件操作入口。生产服务没有新增路由。
- 监督进程只处理本地 `dist/ptdev/` 文件队列中的固定指令，空闲约 30 分钟退出；正常停止清理临时目录，保留显式截图。Windows Job 在监督进程被杀后回收子进程，异常断电可能残留临时文件。系统不允许嵌套 Job 时明确失败。受限的自动化宿主若会在命令结束时清理整个进程树，使用单次 `test`。
- 这是开发工具，不是 OS 安全沙箱。只在可信机器、可信工作区、本地合成数据上使用。不要导入真实数据、切换外部模型或将调试端口暴露到网络。不要并发对同一现场执行有状态命令。
