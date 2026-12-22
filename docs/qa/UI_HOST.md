# 内置界面 v1：契约与验收

仅适用于随应用审查、编译的内置模块；不是卡片 API，也不是第三方脚本的执行环境。界面由玩家选择，与角色卡无关联。

- [注册表](../../internal/webui/static/ui-registry.js)：`id` 唯一、经典 ID 保留，`apiVersion: 1`；不兼容先拒绝，不能部分挂载。`mount(ctx)` 只做一次性初始化，`ctx.lifetime` 收集监听和清理回调。持久控制器在切出时 `deactivate`，再次切入 `activate`，注销或销毁时 `dispose`。切出不等于卸载；非活动控制器不能处理界面操作。
- [宿主](../../internal/webui/static/ui-host.js)：统一菜单选项、首屏、工具栏与面板切换、弹窗返回及通知；内置模块仍使用固定 DOM，不向外部提供任意插槽或特权对象。历史列表、草稿、卡片 frame、剧情由主程序拥有。挂载、激活或打开菜单等生命周期调用失败时回到经典深/浅，保留剧情；不保证捕获任意异步脚本错误。
- [操作](../../internal/webui/static/ui-actions.js)：`ui.snapshot()` 提供只读导航摘要，`ui.run(name, ...args)` 即时执行，[固定操作表](../../internal/webui/static/app.js)包括 `chat.submit/stop/regenerate`、`history.jump/swipe`、`variables.open/apply`、`memory.open/refresh`、`sessions.open` 和宿主控件。延迟操作必须提前捕获 `ui.command(name)`，换局再回来旧回调也返回 false。它只校验调用时机，异步结果仍由各宿主入口再次核对；不是后端权限令牌。
- `ui.on(type, listener)` 返回注销函数，主题卸载自动解绑。`session.changed`、`history.changed`、`variables.changed`、`memory.changed` 是刷新通知，可重复；不计作存档提交。`chat.started/streaming` 是生成过程，只有 `chat.committed` 代表收到成功回合，失败或停止走未完成路径；不可根据正文增量推断成功。`ui.notify` 用于玩家可见提示。

## 复验

基准脚本 `565e55b`，应用 `965a4e2`。Windows x64，隔离数据和浏览器，合成卡与本地模拟上游。先构建新路径的 exe，再执行：

```powershell
node scripts/test-ui-host.mjs
python scripts/test-ui-continuity.py --binary $exe
python scripts/test-ui-continuity.py --binary $exe --desktop
python scripts/browser-regression.py --binary $exe
```

迁移前窄屏 602 楼场景，绯红、晴空、返回经典均看不到阅读锚点 301；只按首行补偿尺寸变化时，宽屏回经典也会丢失 302。改为捕获阅读行，在布局重算期间按它补偿。保留原断言，新增在流式生成中让剧场菜单打开抛错的用例。1440×900 与 360×800 均为逻辑视口，不是真手机。无头 Edge 6/6、桌面 WebView2 6/6（切换时保留草稿、脚本、iframe、流式提交及故障回退，折叠时提示可见，长列表锚点）。原四组 `_test.js` 在合成多楼故事中均通过。Node 注册/清理/异常/跨局命令用例通过，浏览器 28/28，Go 160 项通过，4 项外部 Pi 用隔离 CLI 单独通过。这不是最终 B5 签收。
