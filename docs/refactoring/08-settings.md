# WT-08 · 配置管理与热更新

[返回总览](README.md) · 阶段 1 · 已验收

## 目标与边界

统一配置加载、补丁校验、脱敏视图与热更新语义，保持现有 JSON 键和管理 API 兼容。本线负责后端配置模型。WT-00 负责公共接口及 `handler.go`、`cmd/server/main.go` 接线，WT-09 消费配置视图，本阶段复用文件存储，WT-05 负责后续共享状态改造。

## 现状与依据

在基线 `6082c61` 中，[Config](../../cmd/server/config.go) 承担默认值、文件及环境变量覆盖，部分选项要求重启。[管理入口](../../internal/server/handler.go) 的 `adminConfig`、`saveAdminConfig`、`persistWatchConfig` 又维护局部结构、文件合并与运行态回调。还有 `promoteMixedRegion` 和 `SetOnUIDsDrained` 回调写同一文件，[短信设置](../../internal/server/sms_routing.go)也有直接读文件的路径。缺省、零值和显式关闭并非同义，直接换成整份结构覆盖会破坏现有行为。

## 推荐方案与取舍

推荐提取配置服务，分开原始文档、有效快照、Patch 和脱敏 DTO。先保留现有文件格式，避免同时迁移存储。用字段元数据标注来源、校验和热改/重启范围，不建设通用事件总线。更新按“合并校验→准备资源→持久提交→发布快照”执行，提交后的应用失败必须显式报出待重启或待恢复状态，不能声称已回滚成功。

例如面板只提交 `{"max_request_body":{"mb":16}}` 时，配置文件只更新 `max_request_body_mb` 并删除旧别名 `max_request_body_mib`，保留排程、未知键和原有凭据。该字段按十进制 MB 换算，16 MB 对应 16,000,000 字节。未提供的指针字段不变，显式 `false` 生效。`stream_idle_seconds` 的控制台 `0` 与文件 `-1` 转换只保留在边界适配中。返回保存值、实际生效值及重启提示，避免环境变量覆盖被误认为热改成功。

**配置兼容也是发布前提。** [overlapFingerprint](../../cmd/server/overlap.go) 对加载后的配置及共享目录身份进行校验。对同一文件、环境覆盖和挂载，用新旧解析器对照有效行为和指纹。新增字段、默认值或序列化变化造成不相容时，先设计兼容过渡，禁止跳过校验或修改权威指纹强行接管。用[协议兼容测试](../../cmd/server/overlap_compatibility_test.go)验证协议 1 的嵌套字段顺序、默认值及显式覆盖。不能通过统一对 JSON 键排序来替代现有指纹算法。

## 实施步骤

1. 列出配置的全部读写入口，固化字段优先级及补丁语义。按[请求体上限测试](../../internal/server/body_limit_test.go)迁移第一组字段，再迁移排程和短信配置。
2. WT-08 实现配置服务与现有文件写入的适配，覆盖写入失败，WT-00 完成入口接线。本轮不依赖阶段 4 的存储改造。过渡期所有读改写路径共用同一串行化机制，不能让新旧入口各持一把锁修改同一文件。保留短信忙碌保护和原有持久化回调，避免配置锁重入。`configMu` 只能协调单进程，后台写入与 overlap 成员并存时另验写入资格、指纹和接管条件。
3. 逐组替换重复解析，删除前先证明旧配置可往返且未知字段保留。

## 验收与回退

验收局部保存、并发更新、不可写挂载、非法配置、重启读取及脱敏输出。仅修改日志保留时，短信凭据必须保留。注入写入、同步及关闭失败，确认失败时不把新快照公布为已生效。

交错触发面板保存、监控配置写入、混合区域提升和对接码池移除，确认无关键值回退、已移除项不会被旧快照写回。外部操作使用替身。复用[管理提交测试](../../cmd/server/overlap_management_test.go)模拟文件已变更后请求取消或确认丢失，核对磁盘、运行态、成员指纹和候选是否可接管。

[挂载文件写入回退](../../internal/server/handler.go) 在无法替换文件时可能用 `O_TRUNC` 原地写入。写入失败后即使内存未变，磁盘也可能只剩部分内容。先核对持久文件是否完整、可重读且符合最后确认版本。若不能证明，报告持久状态不确定，暂停继续覆盖、自动重启和版本接管，按受保护的恢复流程核对。回切旧适配器本身不能恢复损坏文件。只有验证持久状态、有效配置和交接指纹一致后才恢复。

## 决策与实施记录

首批只统一请求体上限。其他配置仍走原路径，按字段分批迁移。

### 2026-12-16 · 方案复核 · 规划中

将内存生效、磁盘完整、管理提交确认分开验证，补充单文件挂载写入中断和混合版本指纹测试。

### 2026-12-16 · 反例复核 · 规划中

补充管理端以外的配置写入者、旧别名与实际单位。迁移第一组字段前先检查所有写入路径能否共同串行化。

### 2026-12-16 · 请求体上限 · 实施中

`refactor/settings` 新增 [bodylimit 规则](../../internal/settings/bodylimit/bodylimit.go)和[单元测试](../../internal/settings/bodylimit/bodylimit_test.go)，WT-00 在 [Load 与 normalize](../../cmd/server/config.go)、[组装](../../cmd/server/main.go)和[管理入口](../../internal/server/handler.go)接入。只抽取纯规则，未引入新存储或第二把配置锁。文件与环境中的 0 回默认 8 MB，负数拒绝。显式补丁只允许 1 至 128 MB，省略时保持原值。新键优先，旧 mib 数字按十进制 MB 解释。提交时写新键并清旧键，成功后才在原锁下更新运行值。环境覆盖仍在启动时执行，面板热改后重启可能再被覆盖。

**证据。** WT-09 交叉审查后，WT-00 在相同目录身份下，用临时 Go overlay 对照旧版与新版的 14 组文件、环境变量、null、零值、新旧别名及越界组合。合法值与 `overlapFingerprint` 一致，拒绝文案一致。未更改字段序列化顺序。旧版与新版交接时均可读取旧键 17 MB。

[管理入口回归](../../internal/server/body_limit_integration_test.go)先在旧实现各跑三次，再在新版和定向竞态检测中复验。覆盖新旧别名同时出现、空补丁、运行值和文件不同、区域提升与监控写回并发、未知字段保留。只读目录在创建临时文件时失败，确认返回 500、原文件及运行值不变。仍需覆盖单文件挂载回退路径截断后写入、同步或关闭失败，及 UID 移除回调交错。撤回时三个入口与规则包一起回切，保留现有文件并重新核对指纹。

### 2026-12-16 · 全部后端设置与挂载失败边界 · 待集成验证

- **基线与范围。** 从 WT-00 第二轮交接的首批增量继续，唯一工作树为 `C:/Users/10403/.codex/worktrees/wb-rf-settings/WorkBuddy2API`。本轮暂时独占 `internal/server/handler.go` 的配置拆分，修改 `cmd/server/config.go`，新增配置服务、视图、校验、短信准备、共同文件事务及合成测试。不修改 main、overlap、前端或其他工作树。仍未提交或部署。
- **选择与代价。** 继续兼容 JSON 文件和单文件挂载，不新增数据库配置表、sidecar 恢复日志或第二套读改写锁。`settings.Store` 接管原 `configMu` 的串行化锁。另一个极短状态读锁只保护持久化不确定错误，pending UID 集合使用独立小锁，控制状态读取不等待文件、上游验证或 PG 管理保留。配置服务通过同一读文档、提交出口处理面板、watch、region 提升和 UID 移除。其他凭据/账本文件保留独立 atomic helper，不进入配置管理保留。
- **文档、Patch、快照、视图。** `settings.Document` 使用 `json.Number` 保留未知数字精度，拒绝空根、非对象和多段 JSON。`adminConfigPatch` 与 `validatedConfigPatch` 保留指针的省略/false/0 语义。`configSnapshot` 是受限的文件字段投影。`adminConfigView` 从白名单构造，不返回原始文档或完整短信 Settings。短信合并/凭据预验证独立于持久化，原字段、凭据 profile、旧别名和 H5/任务忙碌保护保留。mode 与 fetch 同时提交时现在同锁验证、同次落盘和同次发布，修复过去 mode 分支漏掉 fetch 发布的问题。
- **默认与排程差异。** Load 的 JSON 字段顺序、文件/环境优先级和 `HasScheduleEnabled` 维持。排程默认与小时校验共用 `settings.Schedule`。发现原完整排程热改把顶层 JSON 当作 schedule 解码，导致保存其他字段也可能恢复开关默认。现仅在排程补丁存在时，从合并后的 schedule 节应用五组时点及开关。checkin/keepalive 显式补丁继续要求非空并排序去重。其他小时列表继续允许空/null，并在运行态解析为启动时的默认小时，文件保留原数组。禁用项的非法旧占位可保留，重新启用必须通过校验。`autoenroll_growth_tasks` 的 hook 原本只在构造时安装，继续要求重启，不假称热改完成。
- **环境和回执。** GET 保留旧字段并增加 `saved`、`effective`、`metadata` 与 `persistence`。顶层 body limit 仍回显实际值。`saved.max_request_body.mb` 使用文件新键/旧别名及默认值，`effective` 从 handler 特性、费率、请求体上限、Upstream RequestPolicy、history、growth 和可用 AutoEnroll 读取。不能直接观察的热改值不伪造。metadata 只列已知非敏感环境变量名、是否非空及应用方式。当前热改值不会重新套环境，重启仍套环境。缺少 callback 的保存返回各字段 `_restart_required` 并汇总至原 `restart_required`。远端 history 仍单列 pending，不当作已回滚。
- **提交接口。** `server.Config.WithConfigWrite func(func() error) error` 在 `configMu` 内只包裹最终持久化，nil 保留串行模式行为。适配器必须在闭包成功后保留本地成功语义。PG 确认丢失由 WT-00 标记管理提交 unknown 并阻断接管，不能伪造文件回滚。`OnConfigPersistenceUncertain func(error)` 在闭包返回前通知，禁止重入 handler。`ConfigPersistenceError()` 只读取状态锁。本进程无清除不确定状态接口。
- **挂载故障分界。** 临时文件准备、写入、sync、close 或 fallback open 失败均为 `not_committed`，目标文件未变。fallback `O_TRUNC` 成功即越过边界，后续 chmod、write、短写、sync、close 失败均为 `uncertain`。即使当前读到完整 JSON，也不能据此证明 fsync/close 成功。成功写后额外比对读回字节，失败或不一致也封锁。内存不发布、后续配置读取和写入均拒绝，回执带 `persistence_state` 和恢复标志。主代理负责把此状态接到持久协调域、重启和接管保护。文件适配器回退不能恢复损坏磁盘。
- **后台 UID 拒写。** 拒绝或失败时保留内存 tombstone，普通 GET/currentSMSSettings 和每次写入前后均过滤，防止后续旧草稿恢复已消耗 UID。成功提交后才清空。`HasPendingConfig()` 不取 configMu。`FlushPendingConfig()` 无 pending 快速返回，否则重新读合并后经同一 authority guard 提交。WT-00 必须在旧后台最终暂停及退休前刷清。双成员拒写时阻止旧停机，回切到唯一 owner 后重试。没有新增磁盘 tombstone 格式，旧进程异常死亡前尚未刷盘的 pending 不能由新进程重建，这是明确恢复边界，不能把普通 readiness 改成写入接口。
- **新增验收用例。** 可注入 temporary/mounted write、短写、chmod、sync、close、读回错误及内容不一致。核对未提交与不确定、磁盘与运行值、sticky fence、临时文件清理。补四类写者交错、guard 拒写后 pending 读取/旧草稿/flush、状态读不等 configMu、排程无关保存/合并/重启、mode+fetch 原子与忙碌保护、脱敏及 saved/effective/env 差异。没有使用真实凭据或生产数据。
- **验证状态。** 本子任务按指令没有在本机编译、gofmt、测试或联网。代码与新用例交 WT-00 在 `tyy2` 统一 gofmt、构建、定向/race、指纹和 overlap/容器演练，并由非实现者审查。本节不能视为已通过。重点审查回调锁顺序、PG 成功与确认不明分离、pending 清空与旧成员退役、混合版本读取和原始保存语义。撤回需整体撤回配置接线及 Store，保留文件。已进入 uncertain 时禁止以代码撤回代替持久恢复。

### 2026-12-16 · watcher 锁序与 UID 草稿冲突整改 · 待远程复验

- WT-00 复核指出 watch PUT 在 configMu 内调用 Status，而真实 `SetUIDWatcher` 的 configured 回调会再次读取 currentSMSSettings。现由 `persistAndApplyWatchConfig` 在同一临界区内完成持久化和 Reconfigure，返回并释放 configMu 后才取 Status。复核 `UIDWatcher`：Status 的 configured/AutoEnroll 查询、tick 的 prepare、任务借用和恢复均在 watcher.mu 之外执行。Reconfigure/Start 持 watcher.mu 时不进入配置回调。新增使用真实 SetUIDWatcher 绑定的 PUT 超时回归及 configMu 被占用时 Status/Reconfigure 的锁序反例。
- 监控 enabled PATCH 现在先取 configMu，再读取最新文档及 watcher 快照，仅修改最新 `autoenroll.watch.enabled`，同锁提交和发布。现有项目、价格限制、间隔和未知 watch 字段保留。只有旧文件尚无 watch 节时才用运行态配置建立初始节。补文件比运行态新、与完整 watch 发布交错的用例。
- `sms.haozhuma.expected_uids` 是可选请求前置条件，不写入配置。提供数组（含 `[]`）时，在 configMu 内与最新、已过滤 pending removals 的 UID 列表比较，保留轮换顺序，按 uids 的 trim/丢空规则对齐。不一致返回 409 / `sms_uids_conflict`。此检查先于其他组校验、合并和外部凭据验证，整次请求均不保存。前端应从 GET 的 uids 建立草稿基线，只有明确重新加入时使用刷新后的基线提交新列表。
- 省略或 null 前置条件保留旧客户端无条件 PATCH 合同。因此不能宣称旧客户端也能识别“旧草稿”与“明确重新加入”。pending tombstone 仍保护尚未提交的移除。成功 drain 清空 pending 后由 expected_uids 识别旧草稿。新增 barrier 交错覆盖成功 drain 后清空 pending、旧合法草稿连同其他组被拒、外部验证调用为零、刷新基线后明确重新加入、空池和旧客户端，以及 pending 过滤基线。
- 本次只增改 handler、配置服务/Patch/短信准备、sms_workspace 和两份合成回归文件。没有修改 `internal/settings/file*` 或 main。未在本机格式化、编译或执行用例，仍交 WT-00 在 tyy2 验证。

### 2026-12-17 · 配置写入与交接复核 · 已验收

独立审查查出启动探测直接截断配置、离线恢复遗漏同步、watcher 状态重入锁、启停监控覆盖旧字段以及 UID 草稿冲突。WT-00 与 WT-08 分别整改。只有初始 owner 探测可写性，探测不截断或替换配置。Linux 原子更名后同步父目录，失败保持不确定。恢复要求独立核验副本，对目标文件和目录重新同步，核对 inode、完整字节及有效指纹。旧版无活成员时不会保留相同的孤立栅栏，须关闭旧版自动重启。详见 [DEPLOY.md](../../DEPLOY.md)。

HTTP 管理请求在已有保留中写入，后台写入须由唯一 owner 另行保留。文件改动不重放，确认回执丢失时仅重试成员事务。候选退出后再次 resume 处理暂缓移除。watch 读取状态发生在配置事务解锁后，启停从最新文档改 enabled 并在锁内发布。新面板提交 UID 清单时附打开抽屉时的 `expected_uids`。冲突返回 409，整个补丁不落盘，不能自行重试。未传前置条件的旧客户端仍支持无条件替换，不具备新面板的旧草稿保护。

`settings5.log` 的 290 项定向测试及子测试通过，包括真实 SetUIDWatcher 绑定、成员失活、重入和同步失败。旧版与候选在 14 组配置中指纹、有效值或拒绝文本一致。只覆盖合成配置与实际本地挂载，未读取生产文件。

### 2026-12-17 · 配置兼容复验

以同一临时目录对旧版和集成版各运行 14 组请求体限制检查，覆盖新旧字段、环境覆盖、零值、空值、无效值及边界。有效值、指纹或拒绝文本逐行一致。高级取号和成长并发的保存条件已由 [WT-09](09-frontend.md#决策与实施记录) 补齐。服务端字段、持久化格式和生效方式保持不变。
