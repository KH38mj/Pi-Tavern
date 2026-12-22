# DevTools 验收记录

Windows x64，独立数据、浏览器配置与模拟模型。CLI 使用[快速入门](../devtools/QUICKSTART.md)中的命令；这是调试工具的验收，不是 B5 候选签收。

- DVT-1 `9f95779`：[机器清单](../devtools/http-api.json)与路由比对 61/61，负向测试 8/8。另用 `401e689` 的 `test http` 验证真实服务入口。成功返回 `user_turn → delta → usage → done → [DONE]`，失败注入 `user_turn → delta → error → [DONE]`，分别两楼和一楼，两例各有 2 条变量事件及 2 条审计。清单检查不证明所有字段与运行时行为一致。
- DVT-2 `401e689`：`python scripts/test_devtools.py` 在独立进程中验证缺失二进制、重复启动、未加载场景、持久连接、截图、退出清理、重复停止。桌面首次发现未配置的 Pi 返回 502，改为在桌面打开前经同一 exe 的设置接口写入本地模拟上游；不隐藏网络错误。`20e0d5a` 去除缺省 favicon 的隐式 404。桌面 `fixture cafe` 后 `errors` 为 0，`network` 为 68/68，停止后现场关闭。
- DVT-3/4 `cbc6cb8`、`99044bf`、`401e689`：CDP 与场景单测 25/25。`test all` 在同一 `20e0d5a` 应用构建上，Edge 和 `--desktop` 均通过。咖啡店实改 118 → 125，后端、同级哨兵、接收、DOM+rAF 四段观察通过，历史 100、118 保留；不主张观测到宿主内部分发或最终像素。三候选 B、四套界面含经典深浅切换通过；602 楼末端分别挂载 13、14 行。全量 Go 160 通过、四项外部 Pi 专项另用隔离的固定版本 CLI 跑过；浏览器 28/28。没有访问个人卡片、付费上游或日用配置。
- DVT-5：`9086ef1` 独立新工作树仅按仓库指引运行；Edge/WebView2 `test all` 均成功，602 楼分别挂载 13/14 行。临时改错 `btnApplyVars` 后 `test cafe` 退出 1（`browser wait timed out`，尚未定位到具体控件），还原退出 0。Web 分步诊断：6 条警告、0 错误、72/72 请求成功；重复停止后无本次现场残留。
