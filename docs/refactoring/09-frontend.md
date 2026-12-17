# WT-09 · 前端模块化与数据管理

[返回总览](README.md) · 阶段 1 · 已验收

## 目标与边界

让页面按资源读取数据、按能力组合交互，减少入口组件和供应商分支耦合。保持现有路由、权限及操作反馈。本线负责前端查询、能力组件与交互测试。后端契约由 WT-00 汇总，配置语义由 WT-08 定义，不改 API 路径来配合组件拆分。

## 现状与依据

在基线 `6082c61` 中，[main.jsx](../../react/src/main.jsx) 同时管理鉴权、导航、全局状态、请求与设置。[dashboardLoad](../../react/src/lib/dashboardLoad.js) 已抽出仪表盘加载，[AccountList](../../react/src/pages/AccountList.jsx) 和供应商组件已有拆分。现有 [package.json](../../react/package.json) 测试入口覆盖纯逻辑，尚不能代表浏览器弹窗、轮询和权限交互已验证。

## 推荐方案与取舍

推荐先建立统一请求客户端和资源 hooks，再拆页面，不先大换 UI 框架或引入全局状态库。查询键包含资源、筛选和权限上下文，支持取消、去重及失效。表单草稿与服务端快照分开。保留内存凭据及既有 cookie 解锁流程，锁定时停止查询，退出时清空缓存。

按变更字段决定刷新范围。仅改备注时，更新所有展示该备注的列表、详情及引用它的缓存。改模型、启停、删除、改组或调整调度规则时，还要使相关的 `/admin/models`、`/status`、分组与容量数据失效，更新 Playground 及日志页的模型选项。与本次修改无关的历史统计可继续使用。按[仪表盘加载](../../react/src/lib/dashboardLoad.js)与[模型清单来源](../../internal/server/handler.go)核对依赖。部分成功或结果不明时，对可能改变的资源只读复查。

将刷新余额、续期、模型查看等动作按能力组合，供应商适配负责差异字段，禁止只因组件复用就给不支持续期的账号显示可执行按钮。后端权限仍是权威，前端隐藏仅用于交互。

对进入 overlap 写入保护的管理动作，同时核对业务回执和 [管理提交状态](../../cmd/server/overlap.go)。`not_started` 表示业务处理尚未执行。`committed` 或 `reconciled` 只说明配置指纹已确认，仍需检查业务结果和逐项回执。`unknown`、断连或无法确认的流式尾部信息不能作为自动重放依据。提示用户核对，优先只读查询状态。

当前保护逻辑跳过 relay 路由、GET、HEAD、OPTIONS 和 `/admin/unlock`。小响应通常从响应头取 `X-WorkBuddy-Management-Commit`，显式 Flush 或超过 1 MiB 的响应可能改用 HTTP 尾部字段。不能假定浏览器和代理一定交付尾部字段，也不能把未进入保护流程的接口一律判为提交失败。区分接口不适用、确认可读、预期确认但不可见三种情况。NDJSON 进度、业务最终回执和管理提交确认分开记录。

## 实施步骤

1. 从现有 `api` 提取错误与 NDJSON 处理，保留兼容字段并补上 [WT-06](06-accounts.md#推荐方案与取舍) 的部分成功回执。基线 `6082c61` 的 `main.jsx` 统一错误转换未保留 `completed_actions`、`failed_action`、`partial`。在抛出错误前按白名单提取并校验这些字段，不能留存整份原始响应。资源层先迁移日志与账号，再迁移设置。
2. 将导航、鉴权、设置页面移出入口，以统一页面清单维护菜单、标题和渲染入口，保留 hash 路由及 React 19 的 Ant Design 补丁。
3. 阶段 1 先用现有账号列表、批量回执和任务样例，模拟新字段缺失与未知供应商。把展示解析与可写账号引用校验分开。未知类型只显示兼容提示，排除出选择和批量操作，不能让整页读取失败，也不能放宽写入白名单。已知类型出现畸形或重复标识仍按原有规则拒绝。
4. 阶段 1 验证旧后端和 WT-08 兼容配置。阶段 3 由 WT-00 安排复验 WT-06/07 的逐项回执、同步等待和取消语义，再评估局部 TypeScript 类型检查。浏览器交互与纯函数测试分别记录。

## 验收与回退

验证编辑后局部刷新、切页取消、筛选竞态、401 重新锁定、重复点击防护及弹窗关闭。输入未完成时不能触发轮询或自动解锁。重新登录不能看到旧身份的缓存，后台刷新不能覆盖草稿。写操作回执不确定时不自动重放。按资源恢复旧加载路径，保留 API 和静态资源兼容，不同时更换后端响应格式。

用唯一提供某模型的账号验证移除该模型后 Playground 选项随服务端清单更新。另测 HTTP 200 带 `stop`、非 2xx 带已完成动作，以及流式回执缺尾部确认。显示已确认的部分，不自动重做整批。

## 决策与实施记录

首批沿用现有加载器。是否引入查询库待账号和配置资源迁移后再评估。

### 2026-12-16 · 方案复核 · 规划中

区分前端首次迁移与后续 API 联调。管理提交结果不明确时只读核对，不能凭 HTTP 状态或统一重试策略重复执行写入。

### 2026-12-16 · 反例复核 · 规划中

取消所有账号编辑只刷列表和详情的假设，补充派生数据失效、部分成功和管理提交确认不可见时的处理。

### 2026-12-16 · 请求客户端与日志页 · 实施中

`refactor/frontend` 从 [main.jsx](../../react/src/main.jsx)提取[请求客户端](../../react/src/lib/apiClient.js)和[日志资源 hook](../../react/src/lib/useRequestLogs.js)，沿用[最新请求加载器](../../react/src/lib/requestStatistics.js)。保留旧错误字段、NDJSON 解析及 HTTP 200 的业务回执。非成功响应只额外保留已校验的三项部分成功信息，不保存整份响应或自动重放写入。WT-00 在复核时让日志页 401 同时取消仪表盘在途刷新，成功轮询不能自行解锁。

**验证。** [客户端测试](../../react/src/lib/apiClient.test.js)与[加载器测试](../../react/src/lib/requestStatistics.test.js)新增 11 项。构建机 Node 22 全套 235 项通过。Vite 构建成功，主 JS 约 1.69 MB，仍有大包提示。保留静态导入，未增加依赖。Chrome 147 使用隔离 profile 和回环模拟响应，验证无汇总的旧响应仍显示日志，快速换筛选后迟到的 401 无效，当前 401 锁定，输入期间不触发日志读取，重新解锁仅显示新身份的结果，切页取消并忽略迟到结果。

**打包与后续。** Windows 自动换行转换导致同名 `index-Cl_wrrJm.css` 多一个回车，首次资源合并按预期拒绝。WT-00 为带哈希的 JS 与 CSS 增加 [.gitattributes](../../.gitattributes)，集成树内 35 个历史资源与 Git 对象逐字节一致。原[合并脚本](../../scripts/merge-frontend-assets.py)不变，复验 35 个旧资源和两个新入口引用通过。未覆盖主目录已有的未跟踪资源，实际发布还须提供当次上一版资产。未迁移账号与设置资源、全部页面的部分成功展示和管理提交尾部确认。回退时成组恢复请求客户端和页面调用，保留旧资源。

### 2026-12-16 · 页面、身份与资源迁移 · 待验收

- 基线与范围　`refactor/frontend` 工作树，起点为 WT-00 首批 18 份源码增量及本套说明。本轮只改 `react/src/` 与本篇。保留首批请求客户端和日志回归，不修改依赖、锁文件、静态产物、后端、凭据或生产实例。
- 决策与依据　继续使用现有 React hooks、AbortController、旧 API 与静态导入。备选查询库会增加依赖及打包/旧资源的兼容成本，本轮先用每身份一个小型资源仓库落实去重、取消和失效。查询缓存、草稿与管理回执各有独立状态，不为组件提取改变后端路径。
- 页面与身份　[页面清单](../../react/src/lib/navigation.js)统一维护 15 个既有 hash 路由、标题、菜单与组别，[静态注册表](../../react/src/lib/pageRegistry.jsx)接入全部渲染入口。[仪表盘](../../react/src/pages/Dashboard.jsx)、[模型页](../../react/src/pages/Models.jsx)、[设置页](../../react/src/pages/Settings.jsx)及[解锁弹窗](../../react/src/components/AdminUnlockModal.jsx)移出入口。保留 React 19 补丁、全部既有设置区块和法律入口。密钥草稿与活动凭据分开，仅显式 `/admin/unlock` 成功建立新身份。[会话](../../react/src/lib/adminSession.js)锁定时取消在途请求、清空资源及凭据头，旧身份或已取消筛选的迟到 401 不能重新锁住新身份。初次 cookie 用现有 `/admin/config` 只读核验一次，后续按页面加载。
- 资源与失效　[资源仓库](../../react/src/lib/consoleResources.js)分别管理 `/status`、`/admin/models`、`/admin/config`、`/admin/accounts`、`/admin/groups` 和 `/admin/playground/options`。账号页不再随 `/status` 的对象变化重复拉取全列表。列表、分组和状态各自保留局部失败。仪表盘的 `/requests` 只在仪表盘加载，与账号/设置修改分开。当前页刷新覆盖页面自己拥有的资源。备注变更使列表、状态及路由选项失效。模型、启停、删除、改组、调度或代理绑定变更同时使模型、分组和容量相关快照失效。旧 config 请求必带的未变化排程字段先与当前快照比较，不能据此把费率保存判成排程变更。CodeArts 组合编辑只发送实际改变的字段，旧完整更新 helper 保留。
- 草稿与能力　[设置动作 hook](../../react/src/lib/useSettingsActions.js)保留旧补丁及生效提示，[DraftForm](../../react/src/components/DraftForm.jsx)只更新未修改字段，保存期间阻止重复提交。不再用配置值作为 Form key 重建草稿。配置快照不可用时禁止保存。未知供应商只保留非敏感兼容摘要，不读取详情、不进入选择或批次。已知供应商的畸形/重复标识仍拒绝。未知类型不会继承 WorkBuddy 的旧能力。Playground 从服务端可用目录移除失效模型，路由选项更新后重新核对分组和账号，读取失败期间禁止发送，保留用户范围供核对。
- 业务与管理回执　[请求客户端](../../react/src/lib/apiClient.js)保留旧错误与 HTTP 200 `stop` 语义。[回执模块](../../react/src/lib/managementReceipt.js)分别记录业务结果、已完成动作和管理确认。`committed`/`reconciled` 不覆盖业务失败。`not_started` 不使未改变的快照失效。部分成功、断连、`unknown` 或缺失确认只触发可能变化资源的只读复查，从不重放写入。可读响应头、接口不适用、确认不可见三者分开。NDJSON 必须有最终业务回执，进度不充当提交证明。旧服务无头与浏览器不可见尾部均明确提示不可见。经 `handoff.IsRelayPath` 核对，`/admin/playground/*` 仍在管理保护范围，公共 `/v1/*` 才是不适用的 relay。Playground 单独展示其头部/不可见确认并绑定身份取消。
- 验证证据　本轮新增 [资源/身份测试](../../react/src/lib/consoleResources.test.js) 14 项、[管理回执测试](../../react/src/lib/managementReceipt.test.js) 6 项、UID 4 项及[设置生效/超时测试](../../react/src/lib/settingsState.test.js) 2 项，共新增 26 项 Node 行为测试。原仪表盘 3 项从入口源码字符串/VM 迁到实际使用的 [dashboardState](../../react/src/lib/dashboardState.js)，原有统计、错误优先级和采样断言保留。文本级 `git diff --check -- react/src docs/refactoring/09-frontend.md` 无错误。本机未执行 Node 测试、构建或浏览器。按委派要求统一由 WT-00 在 `tyy2` 执行，未把新增用例记为通过。
- 风险与回退　不引入新数据格式。可成组恢复入口、注册表、会话、资源和页面调用。不得只撤掉资源仓库却保留新页面入参。真实浏览器的 Ant Design 表单同步、Portal 关闭、轮询时序与代理尾部不可见仍待下列复验。跨 WT-06/07 的新回执与任务取消契约在合流时再对照。本轮以现有接口为准，未声称未来接口已联调。

**浏览器复验清单（待 WT-00 执行）。**

1. 逐个访问 15 个旧 hash，刷新、非法 hash 和浏览器前进/后退。核对标题、菜单及原控件仍存在。
2. 模拟旧配置缺少可选字段与日志缺少 summary。列表仍可读，缺失能力区块不误显示，窗口统计不回退到累计 `/status`。
3. 当前任何管理页 401 都锁定。输入半截密钥期间没有查询或自动解锁。重复点击解锁只发一次 `/admin/unlock`。换身份时旧请求和 Playground 流取消，新身份不显示旧账号、日志、趋势或草稿。
4. 账号页同时模拟分组失败、单供应商部分失败与未知供应商。已知可读账号保留，未知行不可选/不可写，已知畸形或重复标识不能变成可写行。
5. 只改 WorkBuddy、CodeArts 或 Raccoon 备注，核对列表、详情和路由选项更新，没有重拉历史汇总或模型目录。后台状态轮询不额外触发账号全列表读取。
6. 用唯一提供某模型的账号移除模型，再访问 Playground 和日志页。模型/状态/容量/分组选项更新，Playground 清除失效选择，不能保留旧目录模型继续发送。日志筛选仍可保留历史中出现的模型。
7. 设置编辑中触发后台刷新，已改字段保持、未改字段同步。保存过程中重复点击只发一次。保存失败或未知管理提交不清空草稿。关闭、切页、重新打开及身份切换分别核对。
8. HTTP 200 `stop`、非 2xx `completed_actions`、`committed` 配合业务失败、`not_started`、`unknown`、旧服务无头、NDJSON 有最终回执但尾部不可见，以及中途断连。分别显示确认部分与未知部分，没有自动重放。
9. 设置页签到、积分刷新、排程开关及全部可选配置区块。采集、账号导入/导出、授权、分组/密钥和代理等旧页面操作的反馈与关闭行为。
10. 按下节模拟 UID 被后台消耗后的两种保存：只改任务保护不得夹带 UID。明确改 UID 必须用打开时的 `expected_uids`，409 后草稿保留且不会重试。

### 2026-12-16 · 高级设置 UID 并发审查整改 · 待验收

- 审查结论　旧抽屉虽不因 config 轮询重置表单，保存时却用最新 `hz.uids` 与旧表单比较，可能把后台已消耗的 UID 误判成用户新增并写回。改为每次打开冻结非敏感编辑基线，所有 diff 只对该基线。后续 config 更新不替换基线。
- 实际改动　[autoEnroll](../../react/src/lib/autoEnroll.js)新增实际供 UI 使用的基线、表单值、差异补丁及冲突提示 helper。[AutoEnrollAdvanced](../../react/src/pages/AutoEnrollAdvanced.jsx)在显式 UID 变化时，于同一个 `sms.haozhuma` patch 发送 `uids` 和 `expected_uids: [...openingBaseline]`，包括 `[]`。UID 未修改、仅排序、控件未挂载或保存其他平台任务设置时不携带这两项。409 保留当前草稿、禁用本次继续保存并提示先核对/复制再重新打开读取当前配置。不自动重试。保存中的关闭和重复点击也受保护。
- 专项文件　仅本篇、`react/src/pages/AutoEnrollAdvanced.jsx`、`react/src/lib/autoEnroll.js`、`react/src/lib/autoEnroll.test.js`。新增 4 项纯逻辑行为测试覆盖打开后后台消耗、无关保存、缺失/空 UID 字段、空 `expected_uids`、仅排序和 409 保留草稿提示。
- 接口与兼容　依赖 WT-08 对 `expected_uids` 的条件更新及 409 语义。UI 不回退到无条件 UID 替换。旧后端若不接受该字段，应显示失败并保留草稿，不能删去条件后重试。其他未改 UID 的保存维持旧请求形状。
- 验证与后续　仅完成源码和补丁静态核对，未在本机执行测试/构建。由 WT-00 在 `tyy2` 及回环浏览器验证 CAS 接线与抽屉交互，再更新实测状态。本轮未提交、推送或部署。

### 2026-12-16 · 异步完成与生效回执审查整改 · 待验收

- 任务完成读回　审查指出，创建采集任务 POST 后的第一次只读刷新可能先读到旧快照。最终 `AccountList.reload()` 若只命中该成功缓存，就会漏掉采集后的余额/模型变化。新增 `refreshCompletedAccountJob` 明确把账号、分组、状态、模型与路由选项失效并去重读回。[CollectionJob](../../react/src/components/Collection.jsx)经身份资源 context 在首次观察到任务终态时调用，再通知页面回调。因此账号列表、采集中心及其他现有 CollectionLaunch 均接入。普通渲染和备注回调不扩大成全量失效。新增行为测试固定“POST 后旧缓存成功 → 后台完成 → 再读新值”的反例，并断言普通缓存读取不产生请求。
- 生效反馈　[设置状态 helper](../../react/src/lib/settingsState.js)同时读取顶层 `restart_required` 和 `updated` 内显式为 true 的 `*_restart_required`。`useSettingsActions` 的排程、特性、费率、超时、保留策略、请求体限制和会话历史提示均使用同一规则，高级设置也复用。`autoenroll_growth_tasks` 等保存需要重启时不再提示即时生效。旧响应无这些字段时保持原即时反馈。
- 空闲超时　原表单 `Number(values.streamIdle) || 120` 会把用户明确输入的 0 写成 120。改为实际供表单使用的 `upstreamFormValues` / `upstreamFormPatch`，空值才用默认值，显式 0 保留。已核对旧 `handler.go`：HTTP POST /admin/config 接受 0，服务端落盘译为 -1，GET 再译为 0。前端不能把 -1 发给只接受 0/正整数的 HTTP 接口。兼容读取旧原始 -1 时回填 0。
- 变更文件　本篇、`react/src/components/Collection.jsx`、`react/src/main.jsx`、`react/src/lib/useConsoleResources.js`、`react/src/lib/consoleResources.js`、`react/src/lib/consoleResources.test.js`、`react/src/lib/settingsState.js`、`react/src/lib/settingsState.test.js`、`react/src/lib/useSettingsActions.js`、`react/src/pages/Settings.jsx`、`react/src/pages/AutoEnrollAdvanced.jsx`。
- 验证与浏览器补项　新增任务完成读回 1 项及设置语义 2 项，共 3 项行为用例。尚未本机执行。浏览器复验额外覆盖：任务创建后先返回旧模型/余额，完成后菜单及列表变新。无关渲染不重复加载。保存 `autoenroll_growth_tasks` 返回顶层或逐字段重启标志时文案一致。空闲超时输入 0 后请求体仍为 0，服务端 GET 返回 0 时输入框保持关闭状态。

### 2026-12-17 · 页面集成复验 · 已验收

独立审查复现了采集完成后仍命中旧缓存、需重启却显示即时生效及空闲超时 0 被替换为 120 的问题。补入完成时的资源失效、两类重启标志和显式零值转换，另修复 UID 旧草稿覆盖。前端共 261 项 Node 测试通过，Vite 入口为 `index-CRL4tl3X.js` 与 `index-7Ywawb3q.css`。主 JS 约 1.70 MB，仍有体积警告。保留旧资源合并方式，未改为动态分包。

[浏览器回归](../../scripts/test-console-browser.mjs)在临时构建产物目录运行，Chrome 使用隔离 profile、回环 HTTP 和合成响应。第一次登录复验按旧行为期待保留筛选值，新版会随身份卸载页面。新断言要求输入框为空且只能看见新身份的默认查询。另一次账号页实测中，顶部刷新按钮未重新读取账号和分组，已接入当前页面资源清单。复测旧版日志、过期 401、输入期间停止查询、重新登录、离页取消、刷新保留编辑中排程、未知账号展示和主动读回全部通过。未对每个表单做浏览器级写入。

### 2026-12-17 · 阶段 3 新旧接口与部分成功联调

- 交叉检查发现小浣熊备注保存返回部分成功时，列表会重新读取，已打开的详情仍可能显示旧数据。[备注处理](../../react/src/components/RaccoonAccounts.jsx) 现在分别显示已写入、结果不明与冲突，完成后只读刷新详情。结果不明或回读失败时清空旧修订号，不自动重发 PATCH。读取失败独立提示，不改写已经返回的业务结果。
- [浏览器回归](../../scripts/test-console-browser.mjs) 以回环合成响应验证旧日志、会话切换、草稿、未知供应商只读、同 ID 跨供应商批次、成功/失败/跳过、非 2xx 前缀、详情与路由模型重新读取。构建机 `s3ui2-browser.log` 通过全部检查，Node 261 项全过。Vite 构建通过，主包约 1.70 MB，仍有体积警告。此次浏览器使用合成响应，真实 HTTP 处理器另由 Go 端点测试覆盖。

### 2026-12-17 · 阶段 5 配置保护与浏览器复验

- 自动取号高级设置统一使用配置读取结果和保存中的状态。读取失败不能打开新编辑器，已有草稿可保留，恢复读取前禁止提交。高级抽屉与同页开关共用写入保护。成长并发在首次读取失败、重读失败和写入结果未知时禁用提交，保留待核对的输入，用户重新读取后再按实际值决定是否修改。
- [回环 Chrome](../../scripts/test-console-browser.mjs) 用合成接口验证初读失败、重读、保留草稿、重复点击、同页竞争、未知结果与确认保存。最初以文本比较小数输入，实测组件呈现 `7.0`，改为比较实际数值并核实 12 的草稿。原始 GET/写入计数和禁用条件均保留。最终 `ui5final-browser.log` 通过。Node 263 项全过，Vite 成功，主 JS 1,704.82 kB，gzip 537.29 kB，仍有 500 kB 分块警告。
- 未使用生产凭据或真实写入。交互变更可与同版资源整体撤回，保留带 hash 的旧资源。若结果未知，先重新读取，不自动补发。
