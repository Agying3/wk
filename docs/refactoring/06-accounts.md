# WT-06 · 统一账号管理服务

[返回总览](README.md) · 阶段 3 · 已验收

## 目标与边界

基于 `6082c61`，让单条与批量账号管理复用校验、编排和错误契约，保留三供应商能力差异。负责账号管理服务及供应商适配。HTTP 解析、公共契约和 `handler.go`、`cmd/server/main.go` 接线由 WT-00 负责，刷新任务交 WT-07。

## 现状与依据

[account_registry.go](../../internal/server/account_registry.go) 已有复合身份、能力投影与单条修改，但 CodeArts 分支仍通过 recorder 调用另一 HTTP handler。[account_batch.go](../../internal/server/account_batch.go) 区分旧 `uids` 和新 `accounts`，前者按动作走旧提交路径，后者按输入的复合身份逐项返回回执。[分组存储](../../internal/groups/account_batch.go) 与账号状态为不同权威，不能假定跨库原子提交。

## 推荐方案与取舍

统一 `(provider, account_id)`、业务校验、动作计划和错误分类，保留旧 UID 路由的 WorkBuddy 语义。[分组键](../../internal/provider/provider.go)中 WorkBuddy、CodeArts 仍用裸 ID，小浣熊使用 `raccoon/` 前缀。复合身份不能消除旧分组键歧义，保留现有冲突检查，不在本轮改写持久键。分组先校验区域和身份歧义，保存成功后才清除待办。若后续操作失败，逐步报告已完成项与失败阶段。不得重放整批。

**计划共享，提交分开。** [旧版批量入口](../../internal/server/account_batch.go) 对改变状态的非分组批次在末尾显式调用一次 `FlushWithError`，分组走 `ChangeAccounts`。同文件中的 `accountReferenceBatch` 调用[账号动作](../../internal/server/account_registry.go)逐项执行，允许部分成功并为未执行项补回执。保留两种提交方式和各自失败语义，不能用逐项落盘替代旧入口，也不能把一次显式 Flush 等同于跨存储原子事务。

**按回执判断结果。** 对合法复合批次，单项业务校验失败通常继续，遇单项映射为 5xx 或发现取消时停止，未执行项补 `skipped`。即使外层 HTTP 200 也要检查 `results` 和 `stop`。批次整体校验失败可能没有逐项结果，断连后也不能假定收到了完整回执。[小浣熊组合修改](../../internal/server/raccoon.go)可能返回非 2xx 的 `completed_actions`、`failed_action`、`partial`。例如停用、改组已成功而改备注失败，不能回报全部失败或自动重做。与 [WT-09](09-frontend.md#推荐方案与取舍)共用[部分成功样例](../../internal/server/account_alignment_edits_test.go)。

## 实施步骤

1. 列出单条、旧批量、新批量的动作与错误矩阵，先固定不支持、未配置、存储不可用及版本冲突语义。
2. 抽出查询投影与动作计划。分开实现旧批次提交和复合账号逐项提交，分别适配现有 runtime。WT-00 将端点委托到服务，逐条替换 recorder。与 WT-07 先固定任务身份、准入、取消和同步回执，再接入其执行器。
3. 抽出分组编排与恢复步骤，复用单条与批量，保留删除中、重新授权和供应商专属调度限制。
4. [CodeArts 元数据导入](../../internal/server/account_transfer_v2.go) 可能复用[已有待授权账号](../../internal/codeartsruntime/metadata.go)。第一批不新增持久字段。重复导入时若不能证明分组目标和当前状态一致，不覆盖人工修改，返回需要核对的冲突。若要跨重启自动恢复，再参照[小浣熊分组恢复](../../internal/server/raccoon_import.go)单独设计待办记录、预期版本和旧版兼容。未经验证，不将跨重启自动恢复计入本阶段成果。

## 验收与回退

对照[批量测试](../../internal/server/account_batch_test.go)和[复合账号测试](../../internal/server/account_registry_test.go)，检查同一动作的业务校验一致、同 ID 不串供应商、旧批次提交次数和失败提示保持不变。分别测试复合批次第二项为可继续的业务错误和导致停止的存储错误。后者应保留首项结果，第二项失败，后续项跳过。注入分组中断后人工改组再重试，确保不覆盖。按端点回切旧适配器前核对已完成操作和待办，禁止用旧快照逆转成功的分组或删除。

## 决策与实施记录

初次记录仅核查源码与设计边界。后续实施与验证按下列时间记录，未运行的检查不能计为通过。

### 2026-12-16 · 方案复核 · 规划中

取消单条与批量共用提交器的歧义。拆分无格式变更的第一批和可能需要新持久记录的恢复能力。

### 2026-12-16 · 反例复核 · 规划中

补充旧分组键冲突和外层 HTTP 状态与实际变更结果不一致的两种方向，前后端按同一批样例复验。

### 2026-12-16 · 阶段 3 服务边界与重复导入 · 实施中

- 基线与范围　`6082c61` 加 WT-00 同步的 156 项增量，`refactor/accounts`。只改账号专属服务、适配与合成回归，不改公共 HTTP 接线、手动刷新或调度。
- 决策与依据　抽出不依赖 ResponseWriter 或伪请求的查询投影、动作计划及供应商业务函数。单条与两类批次共用适用校验，旧 UID 批次仍在末尾显式 Flush 一次，复合批次逐项提交。保留 runtime 代际、墓碑清理和 accountAdminMu 锁边界。
- 备选与取舍　可继续通过 recorder 复用端点，但该方式把认证、JSON 编解码和错误映射混入业务。选择直接业务调用。CodeArts 重复导入没有持久分组意图，无法区分初次分组中断与人工清空，不能安全地用旧目标覆盖。已有 staging 仅接受当前显式 membership 与目标相同，否则返回 metadata_groups_conflict。首次新建仍可落组，中断后需人工核对，不宣称跨重启自动恢复。
- 首批与回退　先提取详情和删除，再共享动作与 CodeArts 更新，最后加强导入与回归。不新增持久字段，不改变分组键。回退代码前核对已成功修改，不能用旧快照覆盖人工分组。
- 验证安排　仅写合成回归，本机不运行编译、测试或 gofmt，由 WT-00 在 tyy2 格式化和验证。当前未实跑。

### 2026-12-16 · 账号服务首批实现 · 待验收

- 实际接口　[动作服务](../../internal/server/account_actions_service.go) 提供纯输入 `accountActionPlan`、上下文执行器和 WorkBuddy 状态校验。[复合批次](../../internal/server/account_batch.go) 提供无 HTTP 的 `runAccountReferenceBatch`，可注入调用方准入检查。[CodeArts 服务](../../internal/server/account_codearts_service.go) 共用更新和墓碑删除。[小浣熊服务](../../internal/server/account_raccoon_service.go) 返回已完成动作及失败阶段。[WorkBuddy 详情](../../internal/server/account_details.go) 和[删除](../../internal/server/workbuddy_account.go) 直接返回投影或业务错误。`registryRecorder`、伪 Request、回读 JSON 均已移除。
- 锁与提交　旧 UID 批次仍在原 `accountAdminMu` 内应用合法项并在末尾显式 Flush 一次。复合批次逐项提交，业务错误继续，存储错误或取消停止，补齐未执行身份回执。CodeArts 更新和删除、小浣熊组合更新沿用原锁边界，小浣熊 HTTP 适配器持锁到最终投影。WorkBuddy 单条停用和清冷却补用同一账号管理锁及删除中校验，和单条启用、两类批次一致。单条旧 WorkBuddy 入口仍沿用原 `Flush()` 回执，不把它改成批次提交。
- 动作差异　WorkBuddy `clear-cooldown` 仍清认证隔离、冷却与熔断，`clear-local` 仍保留认证、余额及上游限制。CodeArts `clear-local` 仍不支持，`clear-cooldown` 仍只清临时冷却。小浣熊 `clear-local` 仍映射其本地清理。CodeArts 改组先停用，WorkBuddy 改组保留启用状态。旧 UID 批次保留 `ChangeAccounts` 的非空目标与模式规则，新复合批次保留空组和 `append`/`add` 兼容语义，不声称两种提交等价。
- 错误兼容　CodeArts PATCH 保留原业务错误形状，复合启停和删除保留原 `account_busy` 或 `account_action_failed` 映射。原 recorder 隐含的 CodeArts origin 检查移回 HTTP 适配器，批次通过逐项准入回调保留 403 业务失败及其余项继续。WorkBuddy 删除保留各清理待办分类。删除中单条停用和清冷却现在统一拒绝为 `deletion_pending`，避免绕过与批次相同的校验。
- 重复导入　[元数据服务](../../internal/server/account_metadata_service.go) 在管理锁内重读 preview，再调用由 WT-00 提供的 `StageMetadataWithReceipt`。只有该事务确实新建时才允许首次落组，使用 `ResumeAccountGroups` 的事务比较避免覆盖期间的人工分组。复用 staging 时只读核对显式会员记录，空显式会员可以匹配空目标，无记录始终冲突。冲突为 `metadata_groups_conflict`，不新增持久字段。首次落组失败保留禁用的待授权账号，后续需要人工核对和分组，不自动重放旧目标。
- 文件范围　修改 `account_registry.go`、`account_batch.go`、`account_details.go`、`account_transfer_v2.go`、`workbuddy_account.go`、`codearts_account.go`、`raccoon_account.go`。新增四份 `account_*_service.go` 和[服务回归](../../internal/server/account_service_regression_test.go)。没有修改公共 handler、runtime、任务、手动刷新、前端或 `raccoon_import.go`。新 runtime 方法由 WT-00 集成，缺少该方法的专题树不能独立编译。
- 验证证据　仅完成源码阅读与静态人工核对，未实跑编译、gofmt、测试或竞态检查。新增合成场景包括同 UID 双供应商、可继续错误、第二次持久化失败、取消前后回执、删除中校验、分组待办、CodeArts 人工改组与清空、分组写中断、空显式记录、并发 staging 回执、origin 门禁、CodeArts 先停用后失败和小浣熊已完成动作前缀。
- 定向验收　在 tyy2 先格式化涉及 Go 文件，再以 `-count=1` 执行 `TestAccountService`、`TestAccountRegistry`、`TestAccountReferenceBatch`、`TestAccountBatch`、`TestMetadataV2`、`TestCodeArtsHTTPDelete`、`TestAccountDetails`、`TestAlignmentRaccoonCompoundPatch`，随后执行相同关键范围的 `-race`。追加 CodeArts runtime 新建回执的并发与持久化失败测试。由 WT-00 统一记录实际结果，当前不可记为通过。
- 风险与后续　没有跨账号或跨存储事务。断连不代表操作未发生，非成功回执也可能已有前缀成功，禁止整批重放。最终查询失败不能据其推断前序变更已回滚。回退前核对分组和删除待办，不覆盖人工修改。尚未提交、推送、发布、调用真实上游或读取真实数据。

### 2026-12-16 · 独审整改：最终投影失败保留前缀 · 待验收

- 审查发现　小浣熊组合修改的动作失败已有部分回执，但全部动作提交后，最终 `registryAccount` 读取失败仍会走通用错误并丢失成功前缀。基线沿用不满足本轮部分成功要求，已按独审意见修正。
- 实际改动　Raccoon PATCH 的最终读取错误统一走 `raccoonPatchError`，保留 `completed_actions`，标记 `failed_action: readback` 和相应 `partial`。这不是账号动作失败，也不回滚已完成动作。
- 回归与证据　新增 `TestAccountServiceRaccoonHTTPReadbackFailureRetainsCompletedActions`。合成 authority 在备注提交成功后才让 View 失败，端点必须返回非成功状态和停用、分组、备注三项成功回执，恢复读取后核对实际状态，错误正文不得包含私有故障信息。尚未实跑，加入 WT-00 的 tyy2 定向和竞态验证。

### 2026-12-17 · 集成验证与提交边界

- 在 `tyy2` 的 `s3ac.log` 中，首批 232 项账号与相关回归通过。WT-04 作者交叉核对变更计划、旧批次、复合批次、origin 门禁和重复导入，指出最终回读遗漏部分成功回执。整改后的 `s3fix1.log` 含 7 包共 274 项竞态测试通过，覆盖最终投影失败和恢复读取后的状态核对。
- [StageMetadataWithReceipt](../../internal/codeartsruntime/metadata.go) 在事务回调中判定是否本次新建，每次回调都重置标志。已复用的 staging 仅核对当前分组。记录和分组仍分属两次提交。回退或中断后先只读核对账号和分组，再决定是否需要人工处理。

### 2026-12-17 · 阶段 3 验收

集成版本及完整验证见 [WT-00 阶段 3 验收](00-integration.md#决策与实施记录)。全量 3,709 项及关键竞态 607 项通过，范围覆盖多个专题。上文的待验收表示当时专题树交接状态。未执行生产发布。
