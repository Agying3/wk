# WT-03 · 供应商模块化

[返回总览](README.md) · 阶段 2 · 已验收

## 目标与边界

让供应商能力、请求准备和错误解释有明确模块边界，新增供应商无需复制整段 HTTP handler。WT-03 保留各 runtime 的账号与租约实现。WT-02 管尝试和结算顺序，WT-04 管输出，WT-00 管公共契约与入口接线。此项不重写账号状态库。

## 现状与依据

在基线 `6082c61` 中，[provider.go](../../internal/provider/provider.go) 定义模型命名空间和授权列表。`Grants(nil)` 仅授予 WorkBuddy，显式空列表无效。该规则只说明授权列表的默认值，实际入口还要看 [providerAllowed 及各路径的实时复核](../../internal/server/codearts.go)。[WorkBuddy Adapter](../../internal/providers/workbuddy/adapter.go) 目前仅包装请求准备。[codeArtsChat](../../internal/server/codearts_chat.go) 独立校验媒体并使用 CodeArts 规范化，明确不运行 WorkBuddy 的模型别名与推理注入。[raccoonChat](../../internal/server/raccoon_chat.go) 有工具历史整理、费用观察和独立授权复查。协议客户端已在 [providers](../../internal/providers) 下，租约分别在 [CodeArts](../../internal/codeartsruntime/lease.go) 与 [Raccoon](../../internal/raccoonruntime/lease.go) runtime 中。

## 推荐方案与取舍

建议小型适配接口加显式能力描述，保留专用 runtime，不建立统一大账号对象。`Capabilities`、`Prepare`、`OpenAttempt` 是拟议名称，交由 WT-00 定稿。能力应表达媒体、工具、原始透传、费用来源及会话限制。不依赖账号的静态能力检查在获取租约前执行。选中账号后再检查动态目录、余额、凭据代际和实时权限。检查不通过时按未发送路径清理租约。先使用委托包装现有代码，避免为了接口统一把 WorkBuddy 规则强加给其他供应商。模型公开名、原生名、账号标识分别传递，授权按供应商和账号再次核对。

**身份与命名空间**　带 key ID 的已签发密钥按授权列表判断，包括管理员范围的已签发密钥。主 API Key、无 key ID 的管理员会话及 Playground 在供应商判断处有独立分支，仍须保留各自身份校验、分组和账号选择限制。不能给所有身份套用同一默认值。按[授权回归](../../internal/server/codearts_authorization_test.go)覆盖排队期间撤权、重试前改组和 Playground 选择范围未扩大。

当前仅 `codearts/`、`raccoon/` 为这两个供应商的保留前缀。其他带斜杠的名字也可能属于 WorkBuddy。新增前缀前检查存量冲突，禁止把任意斜杠前的部分当作供应商。第四家只在隔离测试中注册，明确测试授权、模型目录、分组键和历史归属，不向生产配置写入模拟类型。

**重试预算**　[CodeArts](../../internal/codeartsruntime/authorization_retry_test.go) 的准入与认证重试共用两次尝试预算，HTTP 200 后的 SSE 认证错误不重放。[小浣熊](../../internal/server/raccoon_chat.go) 的三次上限含首次尝试。除现有可轮转的本地未发送分支外，[客户端](../../internal/providers/raccoon/client.go)只将流前 HTTP 401 且分类为 `authorization_required`、HTTP 402 且分类为 `insufficient_balance` 标记为明确拒绝。HTTP 429、网络错误和流内错误不能据此重放。[WorkBuddy](../../internal/server/handler.go) 保留 `MaxRotate`、已尝试账号集合和限制错误的停止条件。不能把三家的上限相加或统一套用最大值。

## 实施步骤

1. 离线列出三家能力和不支持输入，固化命名空间、旧授权默认值及错误映射样例。
2. 按 [WT-02 终结责任](02-inference.md#终结责任) 返回发送证据、租约句柄和费用状态，保留供应商内部重试计数。适配器不得依赖执行服务的具体类型，双方使用 WT-00 提供的最小接口与模拟实现。
3. 逐家包装请求准备、发送和错误翻译，将 handler 中片段交 WT-00 提取接线。不跨工作树修改共享入口。
4. 阶段 2 通过现有 Chat 输出路径保留 CodeArts 公共模型改写、小浣熊脱敏前费用观察及原始流旁路。将对照样例交给 WT-04，阶段 3 才更换编码器。
5. 用仅支持模型目录和推理的第四家模拟供应商，分别验证模型解析、显式授权、三协议分发与缺失能力拒绝。注册、授权白名单和历史归属策略均需明确，不能只加一个前缀。不得改三个客户端协议处理器来特判新供应商，旧密钥也不能自动获得权限。

## 验收与回退

以假客户端比较每家实际出站请求、授权拒绝、错误码和尝试次数。检查保留命名空间不跨供应商回退，旧裸模型名仍属 WorkBuddy，CodeArts 不套影子费率，Raccoon 结果未知不重放。核对取消、关闭和租约释放。原始透传与 Responses 历史范围保持原语义。按供应商回切旧适配入口，不迁移凭据、账号 ID 或存储结构。

## 决策与实施记录

阶段 2 的注册、准备和分类已合流。以下保留分支交接时的记录，集成接线和构建机结果见末节。

### 2026-12-16 · 方案复核 · 规划中

把依赖账号的动态校验移到选中账号之后，保留发送前复核。先用旧输出适配器验收，解除与下一阶段编码器的相互等待。

### 2026-12-16 · 反例复核 · 规划中

分开授权列表默认值和请求身份特例，补充带斜杠的历史模型、内部重试额度及测试供应商的隔离要求。

### 2026-12-17 · 能力注册与真实准备提取 · 实施中

- 基线与范围　按 WT-00「阶段 2 契约与文件移交」接收 `refactor/provider` 的 106 份既有未提交增量，HEAD 仍为 `6082c61`。本轮只修改 `internal/provider/`、`internal/providers/workbuddy/`、`internal/server/provider_*.go`、`session_identity.go` 及本文。不写三条 Chat、`handler.go`、`codearts.go`、`anthropic.go`、日志和 runtime。没有提交、推送、生产数据、真实上游或部署。
- 目标与备选　目标是让第四家拥有显式能力、授权、目录、分组、会话与历史策略，而三协议继续使用现有转换器。备选是只将三条旧分支包装为函数表。其仍会在目录、命名空间、输入和准备中遗漏新供应商，因此选取不可变描述表与小型回调适配器。保留独立 runtime，避免统一租约接口破坏各家的结算原子性。
- 实际接口　`provider.Registry.Resolve` 同时返回模型和所属描述，保留前缀的格式错误不会落回 WorkBuddy。旧 `provider.Parse`、`Grants`、`Allows`、`GroupKey` 兼容入口保留。静态内建目录缓存并校验构造错误。扩展只通过单个 Handler 的 `providerRoutes` 注入，生产授权白名单没有加入测试供应商。`providerModule` 显式提供启用状态、授权、账号投影、模型目录、三协议分发、会话预规范化、准备、Responses 检查和安全错误。构造阶段拒绝缺少必需回调、重复 ID/前缀及新供应商缺少隔离命名空间。
- 准备边界　`h.normalizeProviderTranscript(id, doc)` 保留小浣熊在身份推断前规范工具历史的顺序。`h.prepareProviderRequest(id, doc, r, resolved)` 返回 `providerPrepared{Body, Document}`。WorkBuddy 复用实际规范化和请求级 prompt rewrite，并保留没有 PromptGuard 时客户端配置的 `RewriteSystem`。CodeArts 克隆、prompt rewrite、图片规范化和请求选项验证均迁入适配器，不执行 WorkBuddy 的别名、工具和推理注入。小浣熊保留原地 prompt rewrite 与捕获字节，原生客户端仍负责剥离网关字段和 native model 改写。
- 接线次序　WT-00/WT-02 在三条 Chat 创建统计后、取得租约前调用准备，保留各自身份错误、准备失败的 HTTP/code/message 和日志路径。原 CodeArts 完整准备块替换为 `prepared.Document` / `prepared.Body`。原小浣熊消息块替换为 `normalizeProviderTranscript`，身份后 rewrite/capture 块替换为 `prepareProviderRequest`。WorkBuddy 保留原 error 分支并改用 `prepared.Body`。不能将准备移到创建统计之前。`codeArtsFailure` 由 WT-00 委托 `classifyCodeArtsFailure`，工作树中保留旧函数用于移交比对，不把两份映射长期并存。WorkBuddy 类别映射提到 `workbuddy.ClassifyResponse`，重放证据归 WT-02。`raccoonReplayEvidence` 只表示既有本地未发送及明确流前拒绝，不从 Finish 推断交付。

| 内建供应商 | 输入与协议 | 费用与重试边界 | 历史/会话/分组兼容 |
|---|---|---|---|
| WorkBuddy | 三协议、工具、图片。音频/文件/视频标记 Forwarded，仅表示沿用现有转发，不承诺所有上游模型支持。保留原始透传 | 上游实值或既有估算。失败已有费用证据不得丢弃。MaxRotate 不变 | 历史与会话保留旧裸空间。裸分组 UID |
| Raccoon | 三协议、工具规范化。媒体标记 Forwarded，不将客户端原样转发当作已验证支持。不启用原始透传 | 上游实值、既有 Free/Rate 估价或未知。三次上限含首次。HTTP 429/网络/SSE 不自行重放 | 历史 `raccoon:`。会话 `provider:raccoon:v1:`。分组 `raccoon/` |
| CodeArts | 三协议、工具与图片。音频/文件/视频明确 Unsupported，保留 `codearts_unsupported_content`。不启用原始透传 | 金额未知，本地结算不适用。runtime 内部共用两次预算，不在适配层再加预算 | 保留既有共享历史空间以兼容已存记录。会话 `provider:codearts:v1:`。分组仍用原 ID |

能力的协议开关由通用分发消费。输入能力由请求准备和 Responses 转换前检查消费。原始透传能力由分发关闭不支持供应商的透传请求。媒体的 Supported / Forwarded / Unsupported 明确区分，费用来源只在上表记录，未新增无法落到统计或结算的静态 `CostSource` 字段。CodeArts 仍在原生图片处理器执行模型多模态及图片详细验证，不能用静态能力代替账号/模型动态检查。

- 第四家离线样例　仅 `provider_registry_test.go` 声明 `fixture/`。显式授权策略允许合成主密钥及显式 fixture scope。存量无授权列表的已签发密钥与裸管理员/Playground scope 不自动获权。合成账号 `only` 映射到 `fixture/only`，目录与推理均检查分组/选择集。三协议流式与非流式复用同一个 fake adapter，覆盖缺失协议、工具/媒体拒绝、保留 native 斜杠、另一个 Handler 无测试注册、会话隔离、双向历史隔离及同供应商 continuation。测试授权通过注入 scope 构造，不改变生产 `Grants` 的三家白名单。
- 静态核查与整改　确认 CodeArts 历史空间继续兼容、空 owner 不因前缀获得身份、任意未注册的 `other/native/model` 仍为 WorkBuddy。确认准备失败留在统计建立之后。发现初始化依赖环风险已交 WT-00 在集成构造中处理。发现 Tools Unsupported 还应覆盖 Chat 的历史 `tool_calls`/`function_call`、tool/function role 及 legacy `functions` 参数，已提供回归测试并交 WT-00 补齐通用检查。不得扫描工具参数或文本中的媒体键。
- 验证证据　只进行源码/调用点静态检查，按本轮约束没有本机测试、gofmt、编译、联网或真实数据。新增 `registry_test.go`、`provider_registry_test.go`、`provider_prepare_test.go` 和 WorkBuddy 分类测试尚待 `tyy2` 执行。WT-00 需先 gofmt/接线，运行三家已有授权/媒体/模型/历史/会话及请求日志回归，再运行第四家样例、WT-02 联合测试与竞态。最终验收及初始化/能力整改结果另追加记录，不能将本节记为已验收。
- 风险与回退　保留三家 Chat 签名及租约/客户端/结算语义。不迁移凭据、账号、分组或历史格式。回退本轮适配文件和会话委托，并由 WT-00 同步撤回 Chat 准备/分类接线，原 runtime 继续处理在途请求。新增命名空间仅属于隔离测试。生产接入其他供应商仍须先核对存量模型前缀冲突并设计持久授权，不因注册成功扩大旧密钥权限。

### 2026-12-17 · 阶段 2 集成与纠偏

[内建模块](../../internal/server/provider_builtin.go) 已替换阶段初的占位类型。首次定向构建暴露注册初始化依赖环，改为在包初始化时构造后只读。准备、分类与会话已接线。旧入口保留委托，未重复保留分类表。旧密钥未指定授权时仅默认授权 WorkBuddy，显式空列表不扩大范围。WorkBuddy 和 CodeArts 维持既有共享历史空间，小浣熊沿用前缀。第四家仅在测试中按 Handler 注入，未改变生产名单。

第二次定向验证中，两条新增样例对旧行为的预期有误。明确账号受限要求 11140 配合明确原因，未说明原因仍属风险标记。孤立工具输出原先会兼容清理，故拒绝样例改为工具批次与调用不匹配。另补齐历史工具调用、旧 function 参数和角色的能力检查。WorkBuddy 的 [分类与可重放证据](../../internal/providers/workbuddy/classify.go) 在适配层产生，是否再次派发由执行层判定。原样例、三协议、第四家、权限和历史已纳入 [WT-00 联合验收](00-integration.md#决策与实施记录)。

### 2026-12-17 · 最终适配边界

三家供应商保留各自的准入事务，新增共用的[释放证据](02-inference.md#决策与实施记录)，无可用账号与提交未确认分开处理。CodeArts 通过请求上下文注入[逐来源的授权复核](07-jobs.md#决策与实施记录)。客户端不读取池内存，也不接管调度与凭据发布。兼容调用者不传检查时保持原入口，生产运行时的目录任务均由运行时注入检查。
