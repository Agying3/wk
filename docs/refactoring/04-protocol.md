# WT-04 · 统一事件与协议转换

[返回总览](README.md) · 阶段 3 · 已验收

## 目标与边界

建立一份内部事件语义，供 Chat、Responses 和 Anthropic Messages 的流式输出与非流式聚合复用，减少重复解析。WT-04 负责输出编码及 `internal/upstream/sse.go`。公共事件契约、`handler.go` 提取与入口接线交 WT-00，供应商解释归 WT-03，重试和结算归 WT-02。协议迁移不同时改变历史存储。

## 现状与依据

在基线 `6082c61` 中，[sse.go](../../internal/upstream/sse.go) 已有 `AggregateWithID`、规范化流和 `StreamRaw`。原始透传明确不修复 `[DONE]`。[handler.go](../../internal/server/handler.go) 中 Responses 先转 Chat，再由 recorder 或 `responsesStreamWriter` 转回，强制关闭透传。续写恢复历史并保留本轮 instructions 位置。[response_history.go](../../internal/server/response_history.go) 与 [responsehistory](../../internal/responsehistory) 管理历史。[Anthropic 入口](../../internal/server/anthropic.go) 也复用 Chat，非流式解析内部 HTTP 响应，流式由 `anthropicStream` 再解析字节流。Raccoon 的[费用观察](../../internal/server/raccoon_chat.go) 必须先于供应商错误脱敏。

## 推荐方案与取舍

建议定义文本、拒绝内容（`refusal`）、推理、工具增量、用量、完成和失败事件，保留上游 ID、索引、结束原因和字段是否缺失。沿用 [SSE 解析与聚合](../../internal/upstream/sse.go) 对只有拒绝内容、只有推理及已有正文的不同处理，不能把拒绝丢成空响应或重复拼入正文。保留上游实际结束标记和本地补写标记的区别。费用观察由供应商适配器负责，输出编码器不估价、不决定重试。

[Responses 终帧逻辑](../../internal/server/handler.go) 可能先调用历史回调，再发送终帧。保留 `finish_reason=length` 转为 `response.incomplete` 的既有语义，按基线核对历史回调，不能把合法长度截断与传输异常混为一类。历史提交后的下游写失败不得重复追加或抹掉已保存记录。结算异常单独记录，遵守 [WT-02 终结责任](02-inference.md#终结责任)。

### 透传与终止条件

在三家供应商的三种协议中，原始透传只适用于已开启该功能且该请求未关闭透传的 WorkBuddy 流式 Chat。CodeArts、小浣熊、Responses、Anthropic 继续走规范化路径。对无拦截的原始流，正文逐字节保留，不补 `[DONE]`。保留 [Chat 入口](../../internal/server/handler.go) 的首帧账号限制检查和[晚到限制拦截](../../internal/server/chat_restriction_stream.go)。遇到晚到限制时，允许补齐该事件的分隔空行，截掉后续内容，不能换号重发。用[现有测试](../../internal/server/chat_restriction_stream_test.go)对照透传开关两种取值。

**兼容样例**　用 WorkBuddy 假上游只发一帧有效正文，随后结束响应，使读取方收到 EOF，既无 `finish_reason` 也无 `[DONE]`。假定无工具、无错误帧、无读写错误，流式走规范化路径。基线对同一输入有以下不同处理。

| 协议 | 流式 | 非流式 |
|---|---|---|
| Chat | [现有流测试](../../internal/upstream/sse_test.go)明确要求成功并补一个 `[DONE]` | [聚合测试](../../internal/upstream/sse_completion_test.go)要求报错 |
| Responses | 规范化 Chat 补出的 `[DONE]` 会触发 `complete()`，可调用历史回调并发出 `response.completed` | 透传 Chat 聚合错误，不追加历史 |
| Anthropic | [流结束检查](../../internal/server/anthropic.go)因缺少结束原因报错，不发正常 `message_stop` | 将 Chat 聚合错误转为 Anthropic 错误 |

阶段 0 固定以上六条样例。阶段 2 和 3 的等价迁移保留差异。仅凭没有读错误的 EOF 不能证明上游有意结束，也不能据此推断交付失败或重新发送。若要收紧 Chat 或 Responses 对这类 EOF 的兼容行为，单列行为变更，先说明客户端兼容性、历史处理和原有测试如何调整。实际读错误、上游业务错误、空流和工具截断单独验收，不能套用正文兼容例外。错误事件后用于结束传输的 `[DONE]` 不代表业务成功。

### 各协议的输出顺序

用三个独立增量依次送入工具 1、正文、工具 0，提供完整的调用 ID、函数名和合法参数，最后发出明确结束标记。Chat 非流式聚合按工具索引排序。Responses 流按首次分配的 `output_index` 保持工具 1、正文、工具 0 的顺序，非流式按 `chatToResponse` 组织正文与聚合后的工具。Anthropic 流先输出正文，收尾时按索引输出工具 0、工具 1。保留工具参数和推理内容的大小限制，不能为统一事件而强制所有编码器采用同一种排序。

## 实施步骤

1. 用合成 SSE 样例分别对照三协议的流式与非流式响应，覆盖拒绝内容、工具参数分片、推理、用量缺失、长度截止、异常断流及超限帧。
2. 经 WT-00 冻结事件字段。与 WT-03 对齐供应商解析，与 WT-02 对齐取消、消费完成和错误通知。
3. 先迁移 Chat 规范化和聚合，再逐一接入 Responses 与 Anthropic Messages。由 WT-00 移动 handler 内转换片段及接线，WT-04 不直接改共享入口。
4. 让下游消费速度限制上游读取，客户端取消时立即传播。禁止为了协议复用把整个长流缓存后再输出。

## 验收与回退

逐项核对顺序、ID、用量和原始字节。显式读错误和业务错误不得转成正常完成。每条响应最多一个业务终态，按协议另验传输结束标记。Anthropic 保持内容块顺序。截断工具参数不得被标记为完整调用。Responses 覆盖跨密钥拒绝续写、小浣熊历史归属前缀、instructions 位置、历史写失败提示和写完历史后终帧发送失败。历史读取与追加前均要复核整条祖先链的归属，旧记录没有可信归属时不得由首个读取者认领。参考[历史归属测试](../../internal/server/response_history_owner_test.go)、[工具顺序测试](../../internal/server/responses_tool_order_test.go)和[用量审计](../../internal/server/usage_return_audit_test.go)。按协议切回旧编码器，历史格式不变。

## 决策与实施记录

阶段 0 已补兼容样例。事件模型与编码器迁移仍在规划中。

### 2026-12-16 · 方案复核 · 规划中

补入原 SSE 已支持的拒绝内容。区分长度截止、传输中断和历史回调已完成后的输出失败，避免重试造成重复历史。

### 2026-12-16 · 反例复核 · 规划中

以 `TestStreamDoneFallback`、`TestStreamNormalPassthroughRegression` 和聚合测试为基准，记录正常 EOF 的不同结果。明确原始流拦截例外和工具交错顺序。六条路径仍需用同一份样例实跑。

### 2026-12-16 · 阶段 0 协议基线 · 已验收

`refactor/baseline-protocol` 的 [4 个回归测试](../../internal/server/refactor_protocol_baseline_test.go) 已进入 [WT-00 集成版本](00-integration.md#决策与实施记录)。在 `tyy2` 用 WorkBuddy 合成上游执行 `go test -count=1 -run '^TestRefactor' ./internal/server` 所覆盖的 22 个场景。旧业务和配置重构版均保留上表六种 EOF 结果。三个非流式请求返回 502。流式 Chat 补一次结束标记，Responses 写入一次历史并报告完成，Anthropic 发错误事件且无正常结束。

另有六种明确结束、六种晚到业务错误、三次历史写入失败和一次历史已提交后终帧写失败。每种均检查上游发送次数和租约归零。此记录只固定已有协议行为，未改动协议实现。后续修改应复跑这些样例，并另验取消、工具参数截断和跨供应商场景。

### 2026-12-17 · 阶段 3 共享解析与结构化消费 · 实施中

- 基线与范围　`6082c61` 加 WT-00 同步的 156 项增量。只修改本专题、SSE 解析及 Responses、Anthropic 编码器和合成测试。
- 决策与依据　采用共享按行解码、快照转增量和公共语义累加。聚合与规范化流都消费相同分类结果。仅给旧字节转换器加事件接口不能消除重复解释，因此不采用。旧 Write 保留兼容解析入口，正常供应商输出通过同步 ChatEventSink 直达编码状态机。
- 接口与迁移　沿用已冻结的 ChatEvent 与 WriteChatEvent，不修改已有对外签名。原始透传跳过事件层。JSON 数字继续使用 float64，内部生成的索引与时间允许 int 和 int64。先替换 SSE 内部解析与公共语义，再接 Responses 和 Anthropic。
- 验收与回退　新增快照、工具顺序、失败后结束、显式及合成结束、背压、取消与预算样例。六种 EOF 和历史回调顺序沿用阶段 0。主代理在 tyy2 统一格式化及测试，本树不运行构建、测试或 gofmt。回退仅撤销 WT-04 文件差异，不修改历史格式或生产数据。

### 2026-12-17 · 快照分歧与资源边界 · 设计已定

基线对同一份 `message` 完整快照存在分歧。Chat 聚合在已有正文后忽略正文快照，却会追加推理、拒答和工具参数。规范化流把正文快照作为新的 delta 输出。采用公共快照游标，只发送已交付前缀之后的后缀，相同快照不重复。正文冲突不能撤销已交付的内容，保留已有内容而忽略冲突部分。此处修正原有分歧，新增 delta 与 snapshot 同帧、累计快照和相同快照的合成回归，尚待构建机验证。

真实 delta 的工具函数名仍保留原帧。Anthropic 继续拼接名称片段，Chat 聚合和 Responses 继续保留各自覆盖语义。完整快照中的重复 ID、名称和参数在公共层去重。与已有参数前缀、ID 或完整名称冲突的工具快照明确报错，不借助后续 finish 或 DONE 拼出假完整调用。部分名称 delta 后仅靠不同的完整名称快照补齐属于无法同时保留三协议旧行为的情况，当前保守拒绝，后续如需支持须明确名称事件语义。

正文、推理、拒答和工具参数共用原有 8 MiB 预算。快照游标额外保留的名称、末次名称和 ID 共用独立 8 MiB 元数据预算，新增 choice 与工具索引合计最多 4096 槽，在分配或拼接前检查，防止空内容绕过字节预算。该限制收紧了原先没有约束的元数据路径，可能拒绝极端工具数量或名称大小的请求。任一超限都返回错误。

基线在单行超过 1 MiB 时立即返回，不补 error 或 DONE。普通 Chat 保留这一输出边界。结构化接受者额外收到失败事件和合成传输结束，因此 Responses 可发 response.failed，Anthropic 发 error，均不得报告正常完成。费用观察仍由现有供应商读取链完成，公共解析不读取账单、不估价、不重试，也不接触历史存储。

### 2026-12-17 · 结构化编码与合成回归 · 待验收

- 实际改动　`internal/upstream/chat_decode.go` 提供公共按行解码、业务错误分类、快照归一化和语义累加，`sse.go` 的 Aggregate 与规范化 Stream 直接复用。规范化 Stream 同步调用 ChatEventSink，保留原始透传、普通 Chat 的无效 JSON 和注释字节兼容。移除未使用的旧累加和工具校验辅助。
- 编码接线　Responses 和 Anthropic 直接消费结构化帧、失败和显式或合成结束，旧 Write 仍可解析序列化 Chat 帧。Responses 保留首次分配输出索引、length 对应 incomplete、历史先于终帧及终帧失败不重放。Anthropic 保留正文先于排序工具、真实名称片段拼接和无 finish 的 EOF 失败，增加收尾幂等。
- 新增回归　`chat_decode_test.go` 覆盖快照、缺省索引、拒答与推理 fallback、EOF、业务错误后 DONE、背压、读取取消、sink 取消、终帧写失败、1 MiB 与 8 MiB、元数据和空索引。`protocol_events_test.go` 对照直接事件与旧 Write 的输出，覆盖协议顺序、名称片段与重复快照、失败不写历史、长度截止、历史错误提示、历史已提交后终帧写失败以及超长行失败。
- 验证证据　本树只进行源码阅读和编辑，未执行编译、测试或 gofmt。`git diff --check` 对已跟踪的 WT-04 源文件未报告空白错误。定向、全量、竞态与格式化由 WT-00 在 tyy2 统一执行，结果应追加于此记录之后。没有提交、推送、部署、真实上游或生产数据操作。

### 2026-12-17 · 交叉审查与兼容验证

- WT-07 作者交叉核对共享解码器、聚合、三条供应商路径和两种转换协议。原始透传、Raccoon 用量观察和脱敏顺序保留，Responses 在完成时只尝试一次历史写入，终帧写失败不重放。直接事件与兼容写入的对照以阶段 0 样例为外部参照。
- WT-00 补充第一帧即超过索引上限的回归，保留明确的预算错误。工具参数按增量构建，用量只在需要聚合时留存。首轮 `s3proto.log` 通过 429 项，后续 `s3jobs.log` 和 `s3fix1.log` 分别通过 301 和 274 项，包含其他专题，后者启用竞态检查。第四家非流式注册样例扩展为直接聚合和旧 JSON 两种交付。

### 2026-12-17 · 阶段 3 验收

集成版本及完整验证见 [WT-00 阶段 3 验收](00-integration.md#决策与实施记录)。全量 3,709 项及关键竞态 607 项通过，范围覆盖多个专题。上文的待验收表示当时专题树交接状态。未执行生产发布。
