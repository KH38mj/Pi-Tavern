# World State & Agent 1.0｜前期调研与选型

**建议先补消息变量，再扩展世界模拟；长聊续航可独立并行。** 对玩家最有区分度的验收是：在同一楼选不同回复，离店三天再回来，两条故事里的任务、物品和知情人都能解释，而且打开历史不会重新请求模型。

本地基线 `5a49afc`，随包 Pi `1.3.0`。这是研究结论与候选方案，不是实施决定、权限变更或新功能验收。沿用 [D01–D05](../DECISIONS.md) 与 [回合语义](../SESSION_LIFECYCLE.md)。8 个专题、2 组交叉复核、1 次分支与替代前端补证。外部证据按链接所指提交的源码、文档或论文区分；本地结果引用[已有验收记录](../MEMORY_CONTEXT.md)，本轮未运行上游程序、真实卡片或模型，未测真实费用。比较的是机制，非完整市场排名，也不推定代码可直接分发。

## 一、建议的决策顺序

| 议题 | 建议 | 另一种选法及代价 | 开发量 / 新增模型开销 |
|---|---|---|---|
| W1–W2 消息状态 | 酒馆存每楼每候选的独立数据，桥接上游读写与事件 | 把恢复快照开放给脚本最省事，但能改坏切候选和重生成的依据，排除 | 高：迁移、回滚、脚本生命周期 / 本地读写 0 次 |
| W3 连续游玩 | 用户一次授权明确预算；容量预警时分批整理，远期摘要也有总上限 | 仅空闲归档保缓存、无新增追赶费用，但高速长聊仍会停；直接开启 Pi 默认压缩会与酒馆重复管理 | 高：双路径、异步失效、二级摘要 / 按实际归档、合并和重试次数计 |
| W4–W5 可解释状态 | 先定义最小事件标识，再做单回合活动视图；逐步覆盖任务、物品和时钟 | 仅展示工具日志快，但无法证明状态已提交；引入另一个工作流引擎会形成第二份状态 | 中到高 / 只读展示和本地规则 0 次 |
| W6 事实变化 | 结构化权威事件可直接生效，台词冲突先作提议，不阻塞聊天 | 每轮自动抽取并覆盖会把误会当事实，还要支付额外推理和检索成本 | 中 / 规则 0 次，模型复核另计 |
| W7–W8 玩法和验收 | 先做单店、两名 NPC、一个有期限任务；合成双路径先过，再定真实评测 | 常驻多 Agent 城镇依赖持续调度、更多推理与可见性控制，首版不推荐 | 中：示范和回归 / 离场规则 0 次，可选叙事按授权计 |

开发量按受影响的存档、运行时、界面与回归范围相对分级，不是工期报价。**0 次只指这个动作自身，不含玩家正常发送。**

## 二、老卡兼容：要分清页面、候选和分支

### 1. 两条容易混淆的上游路径

- **SillyTavern 1.20.1 有真正的分支功能。** [bookmarks.js](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/scripts/bookmarks.js#L178-L255) 复制到目标消息为止的聊天，可在副本上指定候选，另存聊天后给原消息的 `extra.branches` 追加关联。不能因为没有名为 branch 的服务端路由就断言没有分支。其 [syncSwipeToMes](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/script.js#L7193-L7257) 同步候选索引、正文、时间与 extra，不逐项重写助手的变量数组。**数组随深拷贝保留，选中索引改变读取结果**，不等于变量丢失或必须手工覆盖。
- **TavernHelper 的消息变量是候选页数据。** [variables.ts](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/function/variables.ts#L37-L135) 按 `variables[swipe_id]` 读写，聊天变量在 `chat_metadata.variables`。`latest` 过滤系统消息，显式 `-1` 按整个数组取末楼；末尾是系统消息时两者不同。变量越界拒绝和[消息范围读取](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/function/chat_message.ts#L49-L158)不是同一合同。`include_swipes` 包括未选中的候选，不应只返回当前页。
- **写数据、重绘和保存不是一件事。** [助手刷新策略](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/function/chat_message.ts#L172-L198)区分 `none/affected/all`；不刷新仍可保存。[助手删楼](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/function/chat_message.ts#L428-L465) 在普通页面局部刷新时会[重绘前移消息并发渲染事件](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/function/displayed_message.ts#L145-L161)，不等于 [ST 核心删除事件](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/script.js#L1669-L1674)；后者该路径传入新长度，不能当被删楼的持久 ID。

### 2. 分支与替代客户端：按具体差异筛选

选取有独立保存、渲染或多端改动的项目，另取一个非消息层改造作对照。固定提交只说明该版本，不代表整个项目或最新版本。

| 对象 | 核到的差异 | 对本项目的价值与局限 |
|---|---|---|
| ST [1.20.1](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/src/endpoints/chats.js#L664-L696) 与 [staging](https://github.com/SillyTavern/SillyTavern/blob/b48ed9ad108d8c54d52da7fdb8b84cd16d2d38b7/src/endpoints/chats.js#L664-L706) | 保存前竞态检查由 `ctimeNs` 改用 `ino/mtimeNs/size`，两份 `script.js` 也非完全相同 | 借鉴陈旧写检测；SQLite 用版本校验，不复制文件锁 |
| [ungabunga55](https://github.com/ungabunga55/SillyTavern/blob/413289fe331d/src/middleware/tabSession.js#L22-L78) | 单活页签接管、迟到请求拒绝；无页签头不受同样约束 | 测多端旧窗口迟到写，不把页签当授权身份 |
| [Shalistera 固定修订](https://github.com/Shalistera/SillyTavern/blob/097be5384c3a947b0d809b9d06845ff10a88578a/public/scripts/reasoning.js#L1710-L1721)与[回归](https://github.com/Shalistera/SillyTavern/blob/097be5384c3a947b0d809b9d06845ff10a88578a/tests/frontend/ReasoningHiddenBlocks.e2e.js) | 防编辑处理器重复绑定，覆盖双击完成 | 测同一操作只写一次，不推论所有插件都已幂等 |
| [SillyTavernMOD](https://github.com/zhaiiker/SillyTavernMOD/blob/0dd4687e78fe/MODIFICATIONS.md#L12) | 改造重点在服务端认证、配额和扩展 | 未取得其改造候选持久化的证据，不计作另一套变量方案 |
| [TauriTavern ChatSurface v1](https://github.com/Darkatse/TauriTavern/blob/9e19cdfae3044ec95ca99b84e220abb5d3ca37d7/docs/API/ChatSurface.md#L170-L183) 与[助手适配](https://github.com/N0VI028/JS-Slash-Runner/blob/c73b9b497d46eaa704b95159f20a9c4cea611667/src/tauritavern_chat_surface.ts#L16-L76) | 按项目合同，完整消息数组与可回收 DOM 分开；挂载、卸载不伪造业务更新，助手检测托管能力 | 最适合借鉴虚拟列表下脚本生命周期。GitHub 仓库元数据 `fork=false`，按 ST 衍生客户端单列；未实跑其虚拟列表 |

### 3. MVU：异步结果必须能失效

[MVU beta 数据类型](https://github.com/MagicalAstrogy/MagVarUpdate/blob/008f155167284a2201dd68c700199eef195845cb/src/variable_def.ts#L121-L169)区分状态、schema、展示和差量。[开场初始化](https://github.com/MagicalAstrogy/MagVarUpdate/blob/008f155167284a2201dd68c700199eef195845cb/src/function/initvar/variable_init.ts#L135-L201)涉及多个候选；[更新链](https://github.com/MagicalAstrogy/MagVarUpdate/blob/008f155167284a2201dd68c700199eef195845cb/src/function/update_variables.ts#L1672-L1771)会等待监听器，不能把解析、校验、提交、刷新并成一次 UI 事件。[非阻塞解析](https://github.com/MagicalAstrogy/MagVarUpdate/blob/008f155167284a2201dd68c700199eef195845cb/src/function/update/on_message_received.ts#L146-L165)与[对应上游测试](https://github.com/MagicalAstrogy/MagVarUpdate/blob/008f155167284a2201dd68c700199eef195845cb/tests/on_message_received_rendered.test.ts#L76-L107)体现目标消息渲染时序。社区 [mvu_zod](https://github.com/StageDog/tavern_resource/blob/a796a5da2cc5993182d2ed44ddefac156e11af1c/dist/util/mvu_zod.js) 另有事件与 schema 依赖，不能把支持基础 MVU 宣称为支持它，更不能自动加载远程代码。

**本地缺口。** [桥接层](../../internal/webui/static/sandbox-bridge.js)读的是 `postVarsJson` 恢复快照，消息写入明确拒绝；[EJS 路径](../../internal/lorevm/lorevm.go)同样有写入限制。旧审查文档描述的是更早的实现，不能把其中已修的误写当现状。[候选与分支](../../internal/store/sqlite.go)已有带状态历史楼的切换保护，后面还有剧情时应先分支，不能为追求兼容而解除。

**候选方案。** 楼号只用于 API 入参；一次解析为存档、稳定楼 ID、候选身份、修订号。候选可换序或替换时不能只用数组下标。读取区分「旧档无独立记录」和「玩家明确写入空对象」，前者仅做标记过的只读兼容，不把整份快照复制成可写变量。当前会话状态、独立消息数据、恢复快照和展示派生值分开。修改旧楼先判定后续依赖，拒绝过期写；明确要改变后续世界时从该处另开分支。脚本只能在已批准的目标上操作；异步回写再验会话、候选、版本和权限。UI 的重挂载不得成为持久化前提。

## 三、601 楼与 8192 窗口：为什么多做几次摘要仍会失败

**现状。** [既有双路径验收](../MEMORY_CONTEXT.md#第三轮验收)中，同一组合成 601 楼在 65536 窗口完整发送，在 8192 被拦截。不是所有 601 楼都会超限。[生成入口](../../internal/agent/engine.go)在下次非重生成发送前看空闲时间，排除待回复用户楼；[默认设置](../../internal/store/sqlite.go)为 3600 秒、热窗口 30 楼、每批 20 楼。满足条件时该入口尝试一批，不是定时器。旧的超窗重试授权不等于新授权归档。

| 参照 | 真实机制与限制 |
|---|---|
| Pi 1.3.0 [配置](https://github.com/earendil-works/pi/blob/71023aec1546d6d677a65669c5665c0927ce0dd0/packages/coding-agent/src/core/compaction/compaction.ts#L126) / [判定](https://github.com/earendil-works/pi/blob/71023aec1546d6d677a65669c5665c0927ce0dd0/packages/coding-agent/src/core/compaction/compaction.ts#L267) / [切点](https://github.com/earendil-works/pi/blob/71023aec1546d6d677a65669c5665c0927ce0dd0/packages/coding-agent/src/core/compaction/compaction.ts#L446) | 借用不拆工具对的原则。默认预留 16384、最近 20000；若直接套 8192，启用时阈值为负，非负计数总会越线，不是永不触发。不能据此推断实际请求次数。[随包路径](../../internal/pirpc/client.go)已关闭原生自动压缩与重试。 |
| [ST 摘要扩展](https://github.com/SillyTavern/SillyTavern/blob/591f1ebe607ef8939317be695b4c6235b98ae4fc/public/scripts/extensions/memory/index.js#L109-L145) | 默认来源是 Extras，主模型是另一选项。摘要注入本身不保证原文退出请求，不能当硬容量管理。 |
| Gemini CLI [压缩切点](https://github.com/google-gemini/gemini-cli/blob/fd5c103f998a89b2964d221cdd8c4f29e16ce313/packages/core/src/context/chatCompressionService.ts#L60)与[反增检查](https://github.com/google-gemini/gemini-cli/blob/fd5c103f998a89b2964d221cdd8c4f29e16ce313/packages/core/src/context/chatCompressionService.ts#L458) | 借用压缩前后比较，结果更长不能当成功。验证探针也可能增加调用；不移植静默截剧情的降级路径。 |

**容量算例，不是实测分词或报价。** 按[预算函数](../../internal/contextbudget/budget.go)，假设开工具、未另设回复上限，输入约为 `8192 − 2048 − 512 − 410 = 5222` token。假设不含章节的固定负载为 1500，每楼含包装平均 67，601 楼均为可整理的旧历史：

1. 暂时忽略摘要，最多留 `floor((5222−1500)/67)=55` 楼；每次 20 楼，至少 `ceil((601−55)/20)=28` 批。不是 31 批，更不是一次重试就能解决。
2. 28 批后还剩 41 楼，留给**所有章节**的空间只有 `5222−1500−41×67=975` token，平均每章不足 35。若每章连同标题、伏笔等平均 120，实际输入约 `1500+41×67+28×120=7607`，仍放不下。且此时 41 已低于现有自动阈值 50。
3. [归档器](../../internal/agent/magic_context.go)在同一次生成里要求章节和可选记忆，并非每批必定另调一次记忆抽取。它会缩短超过 900 个字符的单楼归档输入；长楼尾部关键线索可能没进摘要。原文仍在，不能声称摘要无损。停用中章也会打断连续覆盖；即使后文已有摘要，不能擅自越过缺口。

**建议的可行性门槛。** 每次发送先估算不能移除的内容。若单条输入或必要设定已经装不下，不发无效归档。窗口已知、用户单独授权后，按预算提前处理最早可替代的完整区间；每批重新计算，净节省不为正就停止。一级章节保留原文范围与详情，二级提要只替换连续、有效、未停用的旧章，保留引用供回查。编辑、分支、候选改变后按依赖失效；迟到结果不可提交。预算同时约束每轮和每局的尝试数、输入输出、等待时间，重试与提要生成也算；仅设现金上限却无可信单价时不能承诺封顶，默认不发。满足授权可自动续上，不靠每批弹窗；限额不足时保留用户楼并明确原因。

## 四、记忆冲突：新增事实、修正事实和角色说谎是三件事

| 项目 | 可验证的机制 | 不应直接套用的部分 |
|---|---|---|
| [MemoryBooks](https://github.com/aikohanasaki/SillyTavern-MemoryBooks/blob/8971577102d1acfce7794139d0d036a341494a64/Start_Here.md#L538-L580) / [分支复制](https://github.com/aikohanasaki/SillyTavern-MemoryBooks/blob/8971577102d1acfce7794139d0d036a341494a64/branchLorebooks.js#L167-L214) | 按间隔和缓冲楼数整理，分支可复制并重绑记忆书；[复核策略](https://github.com/aikohanasaki/SillyTavern-MemoryBooks/blob/8971577102d1acfce7794139d0d036a341494a64/clipReviewPolicy.js#L8)有提议模式 | 复制整本仍须检查分叉点之后的事实；复核、压缩可能增加调用 |
| [st-memory-enhancement](https://github.com/muyoou/st-memory-enhancement/blob/1943ea7c3af3de051143ac04964926ef685487d1/scripts/runtime/separateTableUpdate.js#L36-L164) / [单元格历史](https://github.com/muyoou/st-memory-enhancement/blob/1943ea7c3af3de051143ac04964926ef685487d1/core/table/base.js#L40) | 按候选识别重复操作；单元格有历史 | 整表重建输送大量旧内容；有历史不等于跨状态回滚 |
| [Mem0 OSS 固定版本](https://github.com/mem0ai/mem0/blob/01e71093f862b7a76d83384433f7be3a955da06e/mem0/memory/main.py#L881-L960) | 核对的向量写入主路径先检索、再增量提取并关联旧记忆 | 不应从别处的四操作提示推断此路径自动消解矛盾；检索与写入均可能使用嵌入，不是只有一次推理 |
| Graphiti [矛盾条件](https://github.com/getzep/graphiti/blob/2019b9229f3a7a32ffe1d760da53235dc66ad4f4/graphiti_core/prompts/dedupe_edges.py#L26-L56) / [旧边失效](https://github.com/getzep/graphiti/blob/2019b9229f3a7a32ffe1d760da53235dc66ad4f4/graphiti_core/utils/maintenance/edge_operations.py#L771-L805) | 记录有效期，失效不等于抹除历史 | 借时间语义即可，[图存储与模型依赖](https://github.com/getzep/graphiti/blob/2019b9229f3a7a32ffe1d760da53235dc66ad4f4/README.md#L162-L170)不作为默认安装前提 |

**推演。** “她曾经讨厌咖啡，后来喜欢了”需要两个剧情有效期；“上次把姐姐记成妹妹”是修订错误，记录更正时间和根据；“她当众说讨厌咖啡以隐瞒习惯”只证明她说过这句话。建议增加主体、知情范围、发生时间、记录时间、证据楼和候选；证据不足保留并列说法，不能让最新台词自动胜出。复用[本局记忆修订与锁](../../internal/store/memory_revision.go)，不让提议修改锁定值，不让模型凭猜测改变权威库存。没有证据表明换向量库能解决以上语义问题。

## 五、世界模拟：按故事时间结算，而非按在线时长收费

| 参照 | 证据与取舍 |
|---|---|
| Talemate | [时间重建](https://github.com/vegu-ai/talemate/blob/1c38956cc390d7481181c20419d89254a4018c4d/src/talemate/tale_mate.py#L1742-L1800)、[出场信息](https://github.com/vegu-ai/talemate/blob/1c38956cc390d7481181c20419d89254a4018c4d/src/talemate/knowledge/presence.py#L19-L39)、[按修订与消息锚点分叉](https://github.com/vegu-ai/talemate/blob/1c38956cc390d7481181c20419d89254a4018c4d/src/talemate/server/scene_revisions.py#L104)。最贴近目标；未知出场信息时不应据此让私人事实进入所有角色的提示。 |
| AI Town | [时钟引擎](https://github.com/a16z-infra/ai-town/blob/9a1bd4c5896a93cba8192b82c887ac1138f60294/convex/engine/abstractGame.ts#L7-L85)与[异步行动](https://github.com/a16z-infra/ai-town/blob/9a1bd4c5896a93cba8192b82c887ac1138f60294/convex/aiTown/agent.ts#L235-L300)分离；[定期清理输入](https://github.com/a16z-infra/ai-town/blob/9a1bd4c5896a93cba8192b82c887ac1138f60294/convex/crons.ts#L20-L45)不能直接满足存档回放要求。 |
| Generative Agents | [日程规划](https://github.com/joonspk-research/generative_agents/blob/fe05a71d3e4ed7d10bf68aa4eda6dd995ec070f4/reverie/backend_server/persona/cognitive_modules/plan.py#L41-L165)与[反思](https://github.com/joonspk-research/generative_agents/blob/fe05a71d3e4ed7d10bf68aa4eda6dd995ec070f4/reverie/backend_server/persona/cognitive_modules/reflect.py#L135-L158)可作稀疏触发参考。[研究论文](https://arxiv.org/html/2304.03442v2)的多角色模拟规模和成本不能当作本项目的报价或生产性能。 |
| Evennia | 非 LLM 对照：[可见对象过滤](https://github.com/evennia/evennia/blob/98b9df21c91b111dda7c51c8ab62f42faf4d9dae/evennia/objects/objects.py#L1614)。可见性先由规则决定，再让模型叙述；不能用提示词要求角色假装不知道秘密。 |

**W7 最小示范，尚未制作。** 离店前店员私下收下一封信，约定两日内送出；另一个 NPC 不在场。以同一楼分成 A、B：A 在到期前取回，B 不取。两支都推进三个剧情日。A 不投递，B 只投递一次，路人只知道公开结果而不知道信件内容。只处理时间区间内到期的事件，按到期时间和稳定标识排序；关程序三天不等于剧情过三天。撤销、重载、换候选不应重发信件、重复扣款或再次请求模型。真正发生的外部操作只能说明结果或未知，不能随剧情倒带。

## 六、执行记录要区分工具回执与剧情提交

- [Pi RPC](https://github.com/earendil-works/pi/blob/71023aec1546d6d677a65669c5665c0927ce0dd0/packages/coding-agent/docs/rpc.md#L60-L69)与[事件说明](https://github.com/earendil-works/pi/blob/71023aec1546d6d677a65669c5665c0927ce0dd0/packages/coding-agent/docs/json.md#L48-L68)：受理、消息结束、低层运行结束、`agent_settled` 是不同信号。最后一个也不能代替酒馆数据库提交。直连没有 Pi 事件，仍须用同一业务终态。
- 本地已有[工具调用幂等](../../internal/agent/turn_tx.go)、[回合提交](../../internal/store/turn_commit.go)、[变量变更记录](../../internal/store/vars_events.go)和[按尝试计量](../../internal/agent/metering.go)。建议 W4 关联 `会话/分支 → 楼与候选 → run → 尝试/调用 → 状态事件`，标记已授权、已执行、已暂存、已提交、已撤回、外部结果未知。失败请求仍可能产生用量；强退遗留 pending 不等于免费或可安全重试。
- [OTel GenAI](https://github.com/open-telemetry/semantic-conventions-genai/blob/984cd33869dc48a0121705af82e74f4a49915ac6/docs/README.md#L115-L145)适合借字段分类，不要求上报。按[安全模型](../SECURITY_MODEL.md)补来源版本、耗时、结果类别；默认不展示原始参数、工具结果、密钥或隐式思考。持久化和导出脱敏仍需专项实测。
- [LangGraph 时间旅行](https://github.com/langchain-ai/docs/blob/db75bee5b116376be0fbe4860654801b282f33e2/src/oss/langgraph/use-time-travel.mdx#L14-L22)可重跑节点；酒馆的查看历史只能读已提交结果。借用[检查点与版本](https://github.com/langchain-ai/langgraph/blob/2d0dc8c66c5b11e74e58dbe7fa01a09b28158d26/libs/checkpoint/langgraph/checkpoint/base/__init__.py#L47-L133)思路，不引入第二套工作流。世界状态增量应能解释因果，但不能把已有变量回滚宣传为全世界恢复。

## 七、下一轮验证建议（均未在本轮执行）

| 顺序 | 最小反例 | 需要看到的证据 |
|---|---|---|
| W1 → W2 | 第 20 楼 A=118、B=125；删前一楼、重启、分支、撤权后迟到写；另测空对象、开场与用户楼 | 两个候选独立，旧请求不落到新楼；有后续状态时先分支；会话值和快照不被误改。旧库→新库→旧版只读→新版对照。 |
| W3 可并行 | 601 楼连续发送、8192 窗口；停用中章、摘要反而变长、超长单楼、途中取消或授权到期 | 双路径最终载荷、主请求与额外请求各自计数、来源覆盖、保留用户楼。未授权追赶 0 次，预算不足不循环。 |
| W4 基础关联可与 W1 并行 | 工具返回成功后取消、断电、同 ID 重放、调用结果未知 | 不能显示已提交；用量不重复；查看历史外部请求 0 次。 |
| W5 → W6 | 信件到期时切分支；角色撒谎与偏好实际变化并列 | 对照两支库存、时间、知情范围、事实有效期和修订历史；回滚不改另一支。 |
| W7 → W8 | 离店三天场景重复运行；旧卡、长聊、切换主题、无痕和旧版回退 | 先用合成卡、独立库、回环服务，Edge 与 WebView2 复核；真实重卡、真实模型质量、缓存命中和账单另需授权、样本界限和费用上限。 |

已有脚本可作为对照起点：[历史一致性](../../scripts/test-memory-history.py)、[65/101/601 楼容量](../../scripts/test-context-budget.py)、[重试](../../scripts/test-budget-retry.py)、[逐请求账本](../../scripts/test-usage-live.py)、[权限](../../scripts/test-bridge-policy.py)。它们不是上述新能力已通过的证据。实施前仍须单独确认写权限、旧档降级方式、每轮与每局的额外请求上限及私密事件可见性；本报告不修改路线图、默认授权或数据库。
