# Domainry Agent 生产就绪 TODO

基线日期：2026-12-10  
基线提交：`839754c1fd99a43707495b1e3cf172d09e0034fa`  
目标：不再增加新的架构概念，围绕容量边界、故障恢复、生产监控和 Application 收敛完成上线前验收。

## 状态说明

- `[x]` 已由当前源码和测试覆盖，不重复建设。
- `[ ]` 下一阶段需要完成。
- `延期` 记录有明确触发条件的后续工作，本轮本机收口不等待这些事项。
- `BLOCKED` 表示尚无实施所需的前置条件。

## 已完成基线

- [x] Ready Queue 公平状态已从 Run 行拆到 `_agent_run_scheduler_scopes`；无业务来源的 `priority` aging 已删除，单次 Claim 不再随队列宽度扫描并批量更新老 Run。
- [x] PostgreSQL Ready Queue 使用数据库事务、目标行锁、`SKIP LOCKED` 和 Fence，不引入 Redis 双状态锁。
- [x] Ready Queue 已有唯一领取、语句预算、调度时钟锁等待和宽表查询计划测试。
- [x] Conversation Task List、Task Work、Task Artifact 已覆盖 1/10/100 条固定 SQL 阶段测试。
- [x] Use Case 不再保留共享全量 Roles，改为角色级最小依赖接口。
- [x] 通用 Agent Loop 已通过 Step Driver 与 Conversation 行为分离。
- [x] Heartbeat 已有独立续租超时、主动取消和原始失败原因保留。
- [x] Effect DAG 已改为完成事件驱动，不再等待整批屏障。
- [x] Runtime 已为 Interactive 保留独立 Worker Lane。
- [x] 已覆盖事务级双状态回滚、真实子进程 `SIGKILL`、外部写 Reconciliation、Decision/Projection 原子性和 Effect 多阶段崩溃恢复。
- [x] 已有固定 Runner 性能对比工具、PostgreSQL Benchmark 和 30 分钟 Harness Soak 证据。

## 本轮收口：本机候选验收

**本机验收已收口。** 候选源码为 `5c5b7108d6b0dd1e5ea10033248d3d9777fac337`，本机采用 16 Worker、8 个 PostgreSQL 连接。发布环境容量、完整发布门禁和 24 小时长稳已归入发布前待办。

- **容量**：本机通过档作为开发参考。64/128 Worker 的 10,000 Run 单波结果保留为失败档，部署时按目标负载复测。
- **恢复与架构**：本轮验收采用现有数据库事务、Fence、独立 Engine 和应用依赖边界。普通 Task 使用已冻结的 SQL 预算。
- **长稳**：使用已通过的短时重启演练验收当前恢复和 Drain，另保留用户要求停止的 24 小时长测快照。

### PRD-001 · P0 · 混合负载容量 Runner

根本问题：当前 Ready Queue、Kernel Commit 和 Worker Lane 分别有测试，但缺少 Task、Conversation、Interactive、Effect 同时运行时的容量边界。没有这组数据，无法判断是否需要调度锁分片或进一步拆分资源池。

#### 2026-12-11 本机 PostgreSQL 热路径结论

- 普通 Task 热路径已经依次删除：无 Memory 时的伪 Effect、Prepared/Started 双提交、Provider Settled/Run Complete 双提交、首 Claim 空侧表水合、Provider 输入管理视图水合、Workflow ACK 通用终态事务，以及原子 Claim 返回最新 Kernel 状态后对同一状态的重复读取。
- 真实 Module + Runtime + PostgreSQL、16 Worker、8 个数据库连接、1,000 个普通 Task、Provider 延迟 100ms 的硬门禁结果为 `7.393 SQL/Run`、`131.129 Run/s`；1,000 个 Workflow Callback 全部完成，重复 Claim、丢 Run、旧 Lease、错误业务副作用和未结 Effect 均为 `0`。证据：`/tmp/domainry-agent-ordinary-task-budget-expiry-optimized.json`。
- PostgreSQL 普通 Task 的确定性业务边界为：Admission `1`、Claim+Kernel Start `2`、Provider Dispatch `1`、Provider Settle+Run Complete `1`、Workflow Callback Claim `1`、Workflow ACK `1`，合计 `7` 次数据库往返。余下约 `0.393 SQL/Run` 是 Worker 共用的事务控制、空闲恢复探测和少量候选竞争，不是每个 Run 固定执行的业务阶段。
- 2026-12-11 使用当前工作区重新执行相同 1,000 Run 硬门禁，结果仍为 `7.393 SQL/Run`、`129.776 Run/s`，正确性计数仍全部为 `0`。其中固定业务路径为 `7,000` 条 SQL，另有约 `0.078 SQL/Run` 的候选竞争和约 `0.315 SQL/Run` 的恢复/维护探测及事务控制；继续降低后者会直接改变掉队 Run 与崩溃接管延迟，不能仅为压低指标放宽恢复 SLA。证据：`/tmp/domainry-agent-ordinary-task-budget-current-worktree.json`。
- Ready Queue 终态同步原先按每个 Task 单独执行 `DELETE`，Child Control 一次处理 10 个子任务时因此形成 10 次队列删除。现在同一 Harness Commit 使用一次集合删除和一次多行 upsert；10 个子任务的固定 SQL 从 `34` 降为 `25`，1/10/100 条 Approval 过期仍固定为 `18`。普通 1,000 Task 复测为 `7.388 SQL/Run`、`129.453 Run/s`，正确性计数全部为 `0`；相对 `7.393` 的 5 条差异属于后台探测时序波动，不代表确定性路径低于 7。证据：`/tmp/domainry-agent-ordinary-task-budget-after-batch-ready-queue.json`。
- 对 `8.856 SQL/Run` 是否还能继续优化已按 SQL 指纹复核。当前工作区再次执行 1,000 个普通 Task 为 `7.399 SQL/Run`、`129.811 Run/s`，其中固定业务路径仍恰好为 `7,000` 条 SQL；额外 `399` 条由 `79` 次候选竞争和恢复/维护轮询、事务控制构成，正确性计数全部为 `0`。在现有“Go 纯状态机 + PostgreSQL 唯一事实源 + Workflow 外部回调防重 CAS”语义下，固定 7 次已是合理下限；不得为了把 7 改成 6 而把 Kernel 逻辑复制进 SQL、取消外部回调领取，或放宽崩溃接管 SLA。证据：`/tmp/domainry-agent-ordinary-task-budget-current-final.json`。
- 提交 `30d0ceb2599d02fa9e51d742c0f843118bbb8e40` 将复杂路径从散落行为测试收敛为 PostgreSQL 精确增量预算：Tool 预留/结算分别 `6/6`，Memory 冻结 `4`，审批等待/恢复 `8/16`，终态失败 `11`，重试调度 `10`，过期 Lease 接管 `15`（相对稳态 Claim `5` 增加 `10`）。Memory Candidate 的 8 条集合创建/幂等重放继续固定为 `6/3`，1/10/100 条审批过期继续固定为 `18`。这些是能力被显式触发时的操作预算，不是可以机械相加的完整 Run 总数；无 Tool/Memory/审批/重试时不会执行这些阶段。完整持久化包以本地 PostgreSQL 在 `92.558s` 内通过，机器可读证据：`docs/benchmarks/agent-task-incremental-statement-budget-v1.json`。
- Conversation Interaction 过期维护曾在容量配置的 `5ms` Run Poll 下每 `50ms` 打开一次空只读事务；正常 Interaction TTL 为 `24h`，该频率没有业务价值。过期探测现在不会早于“首个 Interaction 可能过期”的时间，短 TTL 仍保持短周期，普通 TTL 最快每秒一次。相同口径下由 `7.868` 降为 `7.393 SQL/Run`，减少 `475` 条 SQL；剩余高于确定性边界的约 `0.393 SQL/Run` 主要来自崩溃恢复探测和少量 Claim 竞争。
- 普通 Conversation 已建立独立 1,000 Run 诊断口径。根因不是 PostgreSQL 单表并发能力，而是一个业务 Run 被 Application/Repository 拆成大量重复读取和小事务：旧基线为 `140.434 SQL/Run`，第一轮收敛后仍为 `113.877 SQL/Run`、`19.337 Run/s`。
- Conversation 输入授权现由 PostgreSQL Engine 用单条原子 CTE 同时更新 Authorization Epoch、Run Event Sequence 和不可变 Event；Model Input 冻结也由 PostgreSQL Engine 用单条 CTE 同时提交 Step Input、Context Lineage、`context.assembled` Event 和 Run Context，SQLite/MySQL 仍由各自 Engine 实现同一 Port 的事务语义，Repository 未按数据库名称分支。进一步复核发现同一冻结输入曾在 Orchestrator Admission、Effect Prepare 和 Effect Invoke 三处都完整重授权并落 `context.input_admitted`：Admission 不是最终撤权屏障，Prepare 只需要校验并冻结授权 revision，只有 Invoke 前才真正放行 Provider。现在删除 Admission 的重复检查，Effect Prepare 保留完整来源校验但不写 admission，Invoke 前再次校验、核对冻结 revision 并且只落一次最终放行事实；安全检查没有减少为一次。
- Conversation Ready Queue 投影启用后，普通 Send 会写投影，但 Background Task 与 Peer/Delegation 两个独立 Run Admission 入口曾只插入 `_agent_runs`，导致这些 queued Run 永远无法被新 Claim 查询看到。现在所有生产级 queued Conversation Run 入口都在同一事务内写 Ready Queue；计划任务、后台任务、共享 Agent、Peer/委派和 Follow-up 的定向生命周期测试均已通过。根因是新增热路径投影时只改了普通入口，没有审计全部生产者，不是 PostgreSQL 并发或锁问题。
- 同时删除了终态消息事务内重复的 Conversation 读写、`Send` 中对同一实体的重复协作授权读取、无 Summary 时的空 Summary 读取、History 前置根表读取，以及新 Run 的事务型空 Model Input 探测。`ConversationStore.Get` 的主查询由约 `13.27` 次/Run 降到约 `6.64` 次/Run。
- 最新真实 Module + Runtime + PostgreSQL、16 Worker、8 个数据库连接、1,000 个普通 Conversation、Provider 延迟 100ms 的结果为 `78.140 SQL/Run`、`24.221 Run/s`；相对 `113.877` 再减少 `31.4%`，相对最初 `140.434` 减少 `44.4%`。重复 Claim、丢 Run、旧 Lease、Query Error、错误业务副作用和未结 Effect 均为 `0`。证据：`/tmp/domainry-agent-ordinary-conversation-profile-atomic-model-input-1000.json`。
- 收敛输入授权边界后的工作区诊断为 `74.919 SQL/Run`、`45.119 Run/s`；提交 `2ff0912ac9dbb89e45653ef95dd472b0003ce351` 的 clean-source 冻结结果为 `75.986 SQL/Run`、`28.388 Run/s`。两轮均为 1,000 个 Run 全部完成，重复 Claim、丢 Run、旧 Lease、Query Error、错误业务副作用和未结 Effect 全部为 `0`。确定性 SQL 指纹是 `_agent_step_inputs` CTE 从旧基线的 `4,000` 次降到 `2,000` 次：每 Run 恰好一次 Input Freeze、一次 Provider Invoke 前最终 Admission；总 SQL 和本机吞吐受恢复/维护探测时序影响，不把单轮差值宣称为稳定吞吐收益。冻结证据：`docs/benchmarks/agent-ordinary-conversation-profile-w16-r1000-d100ms-2026-12-11-2ff0912.json`。
- 普通 Conversation 的单 Provider 成功结算原先未进入 PostgreSQL Engine 的原子 Harness Commit：同一个 `EffectsSettled` Decision 会退回通用事务，依次读取 committed state、探测子关系、更新 Run、插入 Journal、更新 Effect 后提交。提交 `41d14598e3bb7b0f7b6da87d9c0c111a7023f988` 只把“单 Effect 成功、Run 仍为 running、无业务 Projection”的普通路径收敛为一个原子 CTE；多 Effect、失败 Effect 和带 Projection 的结算仍走原通用路径。1/10/100 Effect 契约测试分别证明结算使用 `1/6/6` 条 SQL，没有把 fast path 错误扩大到批量语义。
- 上述提交的 clean-source 冻结结果为 `70.182 SQL/Run`、`33.263 Run/s`，相对 `75.986` 减少 `5.804 SQL/Run`。1,000 个 Run 全部完成，重复 Claim、丢 Run、旧 Lease、对外 Query Error、错误业务副作用和未结 Effect 全部为 `0`；内部捕获并收敛了 `1` 次 PostgreSQL `40001`，上一基线为 `6` 次。确定性 SQL 指纹为：原子 Effect CTE `0 → 1,000`，独立 Journal `2,000 → 1,000`、committed-state 读取 `3,000 → 2,000`、独立 Effect UPDATE `1,000 → 0`，Run UPDATE 约 `5,006 → 4,001`；BEGIN/COMMIT 受后台时序影响但本轮分别由 `6,298/5,921` 降为 `5,155/4,835`。吞吐仍只记录单轮结果，不宣称为稳定提升。冻结证据：`docs/benchmarks/agent-ordinary-conversation-profile-w16-r1000-d100ms-2026-12-11-41d1459.json`。
- 普通 Conversation 的成功终态原先仍走通用 Harness 事务：一个 `Complete` Decision 会再次读取 Kernel committed state、子关系、Conversation Run、Conversation 根和 assistant message，再分别更新 Kernel、Journal、Conversation、Run Projection，并插入 assistant message/`run.completed`。提交 `3ede606cd383b6da6c2e11cbdaf8246ab8461e3d` 将这个窄路径编译为数据库无关原子计划，由 PostgreSQL Engine 渲染一个 CTE 同时完成 Run CAS、Conversation revision CAS、消息/事件和 Journal；Repository 不判断数据库名称。PostgreSQL Engine 显式声明支持该能力，SQLite/MySQL Engine 显式回退各自原事务实现，不为回退路径增加 PostgreSQL fast-path 预读。普通 Reply 终态为 `2` 次旧投影读取加 `1` 条 CTE；已有 Step assistant message 的路径为 `3` 次读取加 `1` 条 CTE。失败、后台任务、Plan、Memory 和非默认 Agent 继续保守回退。
- 上述终态收敛的 clean-source 冻结结果为 `57.396 SQL/Run`、`54.865 Run/s`，相对 `70.182` 减少 `12.786 SQL/Run`。1,000 个 Run 全部完成，重复 Claim、丢 Run、旧 Lease、对外 Query Error、错误业务副作用和未结 Effect 全部为 `0`；内部捕获并收敛了 `7` 次 PostgreSQL `40001`。确定性 SQL 指纹为：Run 原子 CTE `2,000 → 3,000`，独立 Journal `1,000 → 0`、committed-state 读取 `2,000 → 1,000`、Run UPDATE `4,001 → 2,007`、Conversation UPDATE `2,000 → 1,000`、独立消息/事件 INSERT `6,001 → 4,007`；BEGIN/COMMIT 本轮由 `5,155/4,835` 降为 `3,990/3,729`。吞吐仍只记录单轮结果，不宣称为稳定提升。冻结证据：`docs/benchmarks/agent-ordinary-conversation-profile-w16-r1000-d100ms-2026-12-11-3ede606.json`。
- 普通 Send Admission 原先在 Application 已读取并完成协作授权、执行授权和 Run Envelope 编译后，Repository 入队事务又无条件读取一次相同 Conversation 根投影。提交 `c632ad4d522a9f7340a90b65d4f3c688cc60010d` 改为把已授权快照传给 Admission Port，Repository 仍以该快照的 revision 执行最终 CAS；并发修改会使整个事务回滚，快照已显示 busy、archived 或 delegated 时则回读当前状态，避免并发完成造成假冲突。SQLite/MySQL/PostgreSQL 共用同一 Repository 逻辑，没有数据库名称分支。PostgreSQL 契约将该 Admission 固定为 `9` 条 SQL，未准备快照的入口为 `10` 条；陈旧快照测试证明不会落 Run 或修改 Conversation。
- 上述提交的 clean-source 冻结结果为 `57.543 SQL/Run`、`34.764 Run/s`，1,000 个 Run 全部完成，重复 Claim、丢 Run、旧 Lease、对外 Query Error、错误业务副作用、未结 Effect 和内部瞬态重试全部为 `0`。确定性指纹为完整 Conversation 根查询 `7,000 → 6,000`，而本轮 BEGIN/COMMIT、Ready Queue 空轮询和 Recovery Probe 的时序开销高于 `3ede606` 基线，因此总 SQL/Run 反而高 `0.147`；这份证据只证明固定 Admission 读取减少 `1 SQL/Run`，不把单轮总数或吞吐包装成稳定提升。冻结证据：`docs/benchmarks/agent-ordinary-conversation-profile-w16-r1000-d100ms-2026-12-11-c632ad4.json`。
- Conversation 调度时钟曾实验用进程内集合跳过重复的 `INSERT ... ON CONFLICT DO NOTHING`。全量测试证明数据库被重建而 Store 继续存活时，内存集合会误报时钟仍存在，导致 Ready Queue 无法领取；该实验已撤销。调度时钟存在性继续只由数据库决定，不用进程内缓存替代持久化事实。
- Conversation 容量守卫曾在同一 Claim 中先由共享 Agent 并发检查获取、再由租户 Running 上限重复 `TryLock`；SQLite 下第二次获取被当作“租户忙”吞掉，后台 Run 会永久停在 `queued`。现在一个 Claim 最多获取一次租户守卫并在同一事务内复用；启用容量控制的新 Ready Run 在入队事务中预建守卫，而“先入队、后配置容量”的 Run 会在首次 Claim 时补建缺失守卫。自定义 Agent、Scheduled Background、Human Attention、Feedback Improvement 和 SQLite 全评测包均已覆盖，原先 5 秒稳定超时的场景分别约 `0.25`–`0.71s` 完成。
- 曾实验把 Conversation 的 Kernel Start 和 Journal 一并塞入 Claim 事务。SQL 指纹显示它只净省约 `1 SQL/Run`，却会扩大持有公平调度行的事务临界区；该实验已撤销，不作为优化方案。后续 Conversation 收敛必须在释放调度临界区后合并读取/提交，不能把较重的 Kernel Commit 放进全局公平领取事务。本机单轮吞吐在 `20`–`50 Run/s` 间波动，吞吐结论必须使用固定 Runner 的 baseline/candidate 同机多样本，当前只冻结可重复的 SQL 指纹差异。
- Conversation 尚未达到可接受的最终放大比。当前每 Run 仍约有 `4.0 BEGIN`、`3.7 COMMIT`、`4.1 Run SELECT`、`2.0 Run UPDATE` 和 `4.0` 条独立 Event/Message INSERT SQL；下一轮必须继续按 Decision 合并 Admission/Claim/Execution 边界，不能用扩大连接池掩盖往返放大。
- 原子 Claim 返回的 `RunID / Fence / Revision / Kernel State` 已有 PostgreSQL 契约测试；`RunRuntime.OpenCommitted` 也有“存储读取严格为 0”测试。查询证据现在分别标记 Claim Candidate 与 `harness_committed_state`，不得通过改变统计口径隐藏重复读。
- Task Kernel 在 Revision 0 时以状态摘要作为 `kernel_commit_digest`，第一次 Decision 后该列按协议改为完整 CommitRequest 摘要。Claim 曾在所有 Revision 上都拿状态 JSON 重算并比较，导致合法的重试、Lease 接管和 Provider 取消恢复被误判为物理投影漂移；现在只在 Revision 0 校验状态摘要，Revision > 0 继续由 Journal/CommitRequest 摘要与 Fence 约束，接管和取消恢复测试已通过。
- Task 根快照按设计不保存 Provider/Memory Candidate 明细，Effect 表才是候选事实源。终态 Projection 曾只看根快照决定是否水合，因而在需要提交 Candidate 时得到空集合并拒绝合法终态；现在当前或目标 Projection 任一携带 Candidate 都会从 Effect 表水合，普通无 Memory Task 不增加 SQL。
- PostgreSQL 宽表性能门禁曾继续测旧的 `_agent_runs` Conversation Claim SQL，而生产已改用 `_agent_conversation_ready_queue`，导致门禁与真实热路径脱节。门禁现会灌入并 `ANALYZE` 独立 Ready Queue，再执行生产等价公平查询；4,000 条 Conversation 行下由旧路径本轮 `10.46ms / 3,049 shared hits` 变为真实路径 `1.595ms / 111 shared hits`。整个 `internal/infrastructure/persistence/database/agent` PostgreSQL 测试包已在同一轮执行中通过（`77.436s`）。
- 同口径诊断矩阵（98% Task / 1% Conversation / 1% Interactive、Provider 延迟 100ms，因工作区未形成候选提交，使用 999/9,999 Runs，**不是冻结基线**）：
  - 999 Runs：16/64/128 Worker 分别为 `127.639 / 385.982 / 493.633 Run/s`，`9.428 / 9.204 / 10.869 SQL/Run`。
  - 9,999 Runs：16/64/128 Worker 分别为 `127.671 / 200.690 / 194.757 Run/s`，`9.395 / 9.200 / 9.309 SQL/Run`。
  - 三档正确性错误均为 `0`。长负载下 128 Worker 已慢于 64 Worker，连接池累计等待由约 `1,862s` 增至 `5,224s`；本机 8 连接下的合理点是 64 Worker，继续增加 Worker 只会放大排队。
- 70% Task / 29% Conversation / 1% Interactive 的独立诊断达到 `46`–`52 SQL/Run`。这不代表 Task 优化回退，而是说明 Conversation 仍有显著读写放大，必须在增量预算中单独治理，不能与普通 Task 的 `7.393` 混成一个数字。
- 当前提交 `bb33c62340276840bb9a3ee2ce37cfe274f3469b` 已完成正式 70% Task / 29% Conversation / 1% Interactive、Provider 延迟 100ms 的 16/64/128 Worker × 1,000/10,000 Runs 矩阵；六份 JSON 均绑定源码、Go `1.27.1`、PostgreSQL `16.16`、Darwin arm64 10 logical CPU 和完整负载参数：
  - 1,000 Runs：16/64/128 Worker 全部通过，吞吐分别为 `120.955 / 208.073 / 205.556 Run/s`，SQL/Run 为 `27.218 / 31.393 / 33.923`；重复 Claim、丢 Run、旧 Lease、Query Error、错误业务副作用和未结 Effect 均为 `0`。
  - 10,000 Runs：16 Worker 在 `167.11s` 完整通过，吞吐 `65.494 Run/s`、`27.333 SQL/Run`，10,000 个 Run 与 7,000 个 Workflow Callback 全部终态且正确性错误为 `0`。
  - 64 Worker 在 `81.6s` 完成期限内只观察到 `8,090/10,000` 个终态 Run；128 Worker 在 `65.6s` 期限内只观察到 `7,810/10,000` 个终态 Run。两份失败证据原样保留，不放宽期限、不挑选重跑。超时快照中的 `lost_runs / stale_leases` 是仍未终态的 Run 数，不是数据库行丢失；两档 `query_errors` 均为 `0`。
  - 64/128 Worker 的数据库连接池都只有 8 个连接，累计等待分别约 `4,160s / 7,666s`，Claim P95 分别为 `313ms / 424ms`；数据库锁最长等待仅约 `174ms / 145ms`。根因是 Worker 数远高于当前连接池并叠加 Conversation 多事务放大，更多 Worker 主要变成连接排队，不是 PostgreSQL 单表把所有 Run 串行化。
  - 所有六档均证明 General Lane 饱和时 Interactive 可以由保留 Lane 启动，测试结束后连接占用归零、Goroutine/Heap 有界；但 64/128 Worker 的 10,000 Run 容量门禁未通过，因此 PRD-001 仍未完成。
- Conversation 热路径收敛到提交 `1fcee69cdcda4ae66d76139fca5a10982aff313f` 后，以完全相同的 70/29/1、100ms、8 连接口径重新执行正式六档矩阵。1,000 Run 的 16/64/128 Worker 全部通过，吞吐分别为 `121.540 / 213.491 / 221.959 Run/s`，SQL/Run 为 `21.532 / 26.088 / 28.304`；相对 `bb33c62` 的 `27.218 / 31.393 / 33.923` 每档均减少约 `5.6 SQL/Run`。正确性错误全部为 `0`，Interactive 保留 Lane、资源有界和连接归零均通过。
- 新 10,000 Run 矩阵中，16 Worker 在 `160.36s` 通过，吞吐 `67.560 Run/s`、`21.6655 SQL/Run`，相对旧基线的 `27.333 SQL/Run` 明确下降；7,000 Task、2,900 Conversation、100 Interactive 和 7,000 Workflow Callback 全部终态，正确性错误为 `0`。64 Worker 仍在原期限内失败：Task 7,000、Interactive 100 全部完成，但 Conversation 仅完成 `548`，其余 `2,352` 仍 queued。128 Worker 同样失败：Conversation 完成 `401`、queued `2,489`、running `10`，超时快照保留 `2` 个在途 Effect；这些未终态计数不得解释为数据丢失或错误副作用。六份冻结证据：`docs/benchmarks/agent-mixed-load-capacity-w{16,64,128}-r{1000,10000}-d100ms-2026-12-11-1fcee69.json`。
- 新失败档的 64/128 Worker 仍只有 8 个数据库连接，累计连接池等待约 `4,261.9s / 7,662.1s`，数据库最长锁等待约 `183ms / 281ms`。固定 SQL 收敛已改善短档和 16 Worker 长档，但没有消除“Worker 数远高于连接数”时的连接排队；PRD-001 继续保持未完成。旧的 16/24 连接临时样本来自更早源码且未绑定提交，不能替代当前源码的可配置连接池复测。
- 提交 `73309fa1bf171f9f4fb1b41d2457541a15daacc8` 将容量 Runner 的数据库连接数改为显式 `AGENT_CAPACITY_DATABASE_CONNECTIONS`，默认仍为 `8`，并写入 JSON 的 `config.database_connections`；连接池实验不再通过修改源码制造不可复现样本。当前源码的 64/128 Worker × 10,000 Run、16 连接复测仍失败：64 Worker 的 Conversation 完成数仅由 8 连接的 `548` 增至 `725`，128 Worker 仅由 `401` 增至 `421`。64 Worker 的池等待由约 `4,261.9s` 降至 `3,589.7s`，但 Claim P95 由约 `584ms` 升至 `819ms`、最长数据库锁等待由约 `183ms` 升至 `722ms`；增加连接把部分池外排队推进了数据库锁临界区，没有形成线性扩容。
- 当前源码的 64 Worker × 10,000 Run、24 连接复测同样失败且更差：Conversation 只完成 `380`，其余 `2,520` queued；池等待继续降至约 `2,767.0s`，但 Claim P95 升至 `1.081s`，同时等待数据库锁的连接最高达到 `23`。因此本机失败根因不能再归为 PostgreSQL 连接数设置过小，继续增加连接只会扩大共享事务临界区竞争。16/24 连接失败证据原样保留：`docs/benchmarks/agent-mixed-load-capacity-w{64,128}-c16-r10000-d100ms-2026-12-11-73309fa.json` 与 `docs/benchmarks/agent-mixed-load-capacity-w64-c24-r10000-d100ms-2026-12-11-73309fa.json`。
- 复核容量 Runner 后确认旧矩阵并不是真实混合到达：它先提交剩余所有 Task，再提交所有 Conversation，16,000 容量的本地 FIFO 因此把 Task locator 整批排在 Conversation 前面。提交 `eba16fed537ba193b70e5810ceb12fe428002c0f` 保留最初 `workers-1` 个 Task 作为 General Lane 饱和门，之后用平滑加权轮转按配置比例交错提交 Task/Conversation；生产 Runtime 不写死 70/29 配额。相同 64 Worker、8 连接、10,000 Run 门禁由旧 Runner 的 Conversation `548 completed / 2,352 queued` 改善为 `2,265 completed / 635 queued`，总终态达到 `9,341/10,000`、`114.464 Run/s`，但仍未通过 81.6 秒期限。证据：`docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-eba16fe.json`。
- 曾把生产本地唤醒队列按 Source 强制 1:1 轮转以补偿旧 Runner 的批量顺序。64 Worker 失败样本只完成 `4,395` 个终态：Conversation 提高到 `1,878`，Task 却只完成 `2,473`；根因是 29% 的重 Conversation 被按约 50% 执行份额过度调度，总吞吐降至 `54.257 Run/s`。该生产改动已撤销，失败证据保留为 `docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-cff0c13.json`；测试造流量错误不能靠生产静态权重补偿。
- 三个 Runtime/Claim 节流实验均被同口径证据否定并撤销：容量守卫下移会让未拿到守卫的事务先多做一次 Conversation 根读取，结果仅 `9,259` 个终态、Conversation Claim P95 `194ms`；阻塞式进程内 Claim 闸门虽把池等待从约 `3,993s` 降到 `360s`，却让等待闸门的 locator 占住 General Worker，只完成 `8,582` 个终态；非阻塞闸门丢失过多实时 Conversation wake hint，只完成 `8,179`。对应证据：`docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-ac90a03.json`、`docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-9a6fd76.json`、`docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-b73ec9d.json`。数据库 Lease/Fence/容量守卫仍是跨实例正确性边界，不用进程内锁替代；在当前 Worker loop 未提供“领取后立即补充执行槽”的模型下也不再增加本地 Claim 闸门。
- 将空 Memory Candidate 恢复探测从每次 Conversation Claim 前移到“未领取到 Run”之后，虽然减少 SQL，却移除了现有的隐式 Claim 节流，导致 Task/Conversation 更激烈争用 8 个连接：仅 `8,061` 个终态，Conversation Claim P95 升至 `249ms`、池等待约 `4,137s`。该实验已撤销；在建立独立且有界的恢复调度前，不能只按空查询数量删除当前 pacing。证据：`docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-ef57479.json`。
- PostgreSQL Conversation 普通新 Claim 曾实验把 Run CAS、`run.started` Event、Ready Queue 删除和 tenant/user 公平游标更新合成一个原子 CTE。契约层稳态由 `12` 降到 `8 SQL/Claim`，但 64 Worker 容量样本只完成 `7,919` 个终态，Conversation Claim P95 由混合 Runner 基线的 `148ms` 升到 `253ms`，池等待约 `4,151s`；大 CTE 在持有租户容量守卫时同时触碰更多表和索引，缩短往返却扩大单语句锁临界区。生产 fast path 已撤销，失败证据保留为 `docs/benchmarks/agent-mixed-load-capacity-w64-r10000-d100ms-2026-12-11-0c3fb1c.json`。后续 Claim 优化必须先缩小容量守卫内的职责或改造容量计数事实，不能继续把写入机械合并进守卫事务。
- PostgreSQL 单表本身不会把不同 Run 串行化；当前长负载拐点来自本机 8 连接池、恢复探测和少数共享调度行的竞争。生产连接池与 PostgreSQL 参数仍需在部署环境复测，但不能替代代码侧往返收敛。
- Claim 的“单次操作 SQL 固定”与“拿到一个 Run 前需要尝试几次”现已分开验收。`TestConversationReadyQueuePostgreSQLStatementBudget` 将普通新 Claim 固定为 `12 SQL/次`、Lease 接管固定为 `10 SQL/次`；1,000/10,000 Run 冻结证据中的 `claim_candidate_statements` 都与实际 candidate attempt 数相等，证明每次候选尝试始终只有 1 条 candidate SQL。两档每个成功 Claim 的尝试数分别为 `1.071/1.093`，差异来自并发竞争和空尝试，不是 SQL 数随队列宽度增长。证据：`docs/benchmarks/agent-mixed-load-capacity-w16-r{1000,10000}-d100ms-2026-12-11-1fcee69.json`。
- 数据库特有 DDL 已从通用 `schema.go` 移回具体 Engine：PostgreSQL Engine 负责 sequence 与 partial takeover index，SQLite Engine 负责 partial index，MySQL Engine 负责完整复合索引。SaaS Workflow Callback 的领取/释放/确认也已补齐远端 CAS Port，Module/SaaS 不再因部署方式丢失终态投影能力。当前工作区已通过带本地 PostgreSQL 的 `go test ./...`、`go vet ./...`、`go build ./...` 和 `git diff --check`。

新增 P0 收敛项：

- [x] 按数据库方言装配独立 Engine；Application/Harness/Repository 热路径不再按数据库名称分支。
- [x] PostgreSQL 普通 Task 的单 Effect 终态用一条 CTE 提交 Run CAS、Journal、Effect 和业务 Projection。SQLite/MySQL 各自实现相同事务语义。
- 延期：将单语句路径扩展到其它 Decision。多 Effect、依赖、事件、Outbox 等当前由事务提交。只有对应路径的性能证据显示明确收益时才扩大 CTE 覆盖。
- [x] 合并普通 Task 的 Claim 与 Kernel Start，避免领取后再次读取并单独提交 Start。
- [x] 新执行直接复用已领取的不可变 Provider 输入；只有租约接管/崩溃恢复才从数据库重建，不在正常路径重复读取完整 Run。
- [x] 普通成功路径保留五个业务边界：Admission、Claim+Start、Provider Dispatch、Provider Settle+Run Complete、Workflow ACK；Workflow 外部调用增加数据库 CAS 领取，不新增业务状态边界，并阻止正常线程与恢复线程重复回调。
- [x] 以“单 Provider、无 Tool、无 Memory、无审批、无重试”的 Task 为硬门禁：完整 Run 最多 `10` 次数据库往返，越低越好；BEGIN/COMMIT、空表查询和恢复扫描均计入，不修改统计口径掩盖结果。当前实测 `7.393 SQL/Run`。
- [x] Tool、Memory、审批、失败、重试和租约接管分别建立增量预算，不得让复杂路径成本重新无条件施加到普通 Run。

实现范围：

- [x] 使用可控制延迟的本地 Mock Provider，支持 `100ms`、`1s`、`10s` 三档响应时间。
- [x] 同时产生 Task、Conversation 和 Interactive Run，允许配置各类负载比例。
- [x] 第一档矩阵：16/64/128 Worker，1,000/10,000 排队 Run；64/128 Worker 的 10,000 Run 档失败证据保留，不能视为容量验收通过。
- [x] 在 General Lane 被长 Task 占满时注入 Interactive Run，并验证其在 Provider Gate 释放前已由保留 Lane 启动。
- [x] 输出结构化 JSON 证据，不以终端日志作为唯一结果。
- [x] 记录 Ready Queue Claim P50/P95/P99、Interactive 入队到执行 P50/P95/P99、吞吐量、SQL/Run、WAL/Run、连接池等待、数据库锁等待、Goroutine 和 Heap。
- [x] 所有结果绑定源码提交、Go 版本、PostgreSQL 版本、CPU、Worker 数和负载参数。

验收标准：

- [x] 本机 16 Worker / 8 连接通过档无重复 Claim、任务丢失或错误业务副作用。旧 Fence 由独立的接管与提交拒绝测试验证。
- [x] General Lane 饱和时 Interactive 仍由保留 Lane 启动，不能排在长 Task 后面。
- [x] 1,000 与 10,000 排队 Run 下单次 Claim 的 SQL 数保持固定；总候选尝试次数允许随竞争变化并单独记录。
- [x] 无数据库死锁、无无界 Goroutine/Heap 增长、无连接池永久等待；当前失败是有界完成期限内未清空积压，不得混淆为资源泄漏。
- [x] 首次固定 Runner 结果冻结为容量基线；后续不得通过放宽阈值掩盖回归。

主要位置：

- `internal/application/run_execution_runtime.go`
- `internal/infrastructure/persistence/database/agent/harness_postgres_acceptance_test.go`
- `internal/infrastructure/persistence/database/agent/harness_postgres_soak_test.go`

### PRD-002 · P0 · Effect/Worker Benchmark 与自动性能门禁

根本问题：`.github/workflows/performance.yml` 原先只有手动 `workflow_dispatch`。原有门禁覆盖 Kernel、Model Context、Provider Projection、Harness Commit 和 Ready Queue，但没有 Effect DAG 和混合 Worker Runtime，因此不能自动阻止本轮新增路径发生性能回退。

#### 2026-12-11 完成结论

- Effect DAG 已增加 64 Effect 的独立读、冲突写、依赖链、宽 DAG 和批处理 Handler 五组基准；前四组冻结纯内存计划编译/校验成本，批处理组覆盖真实 Prepare/Execute Batch 路径。
- Worker Runtime 已增加 Task-only、Interactive-only、Task/Conversation/Interactive 混合和 General Lane 饱和四组真实 worker-loop 基准。General Lane 饱和组先占满 15 个通用 Worker，再只测保留 Interactive Lane 的推进成本，不以直接函数调用冒充 Runtime 调度。
- Worker 微基准固定 `-cpu=1` 和 `100000x` 工作量。PRD-001 负责多核容量边界；这里固定调度环境是为了让同机 baseline/candidate 比较代码回归，而不是比较操作系统的 goroutine 放置抖动。
- Workflow 现支持 `workflow_call`、手动运行、相关路径 Pull Request 以及 `main` push。PR 使用 base SHA、main push 使用 push 前提交，普通文档改动不触发；执行、调度、持久化、门禁工具和画像变更会触发固定 Runner。
- 本机将完整输出与自身比较，40 个 Benchmark 全部进入机器可读报告并通过；新增 9 个 Benchmark 均有 baseline/candidate 各 7 个样本。门禁继续由既有实现拒绝缺样本、Benchmark 缺失、Runner 不一致、阈值回退和 SQL 放大。

实现范围：

- [x] 增加 Effect DAG Benchmark：独立读、冲突写、依赖链、宽 DAG、批处理 Handler。
- [x] 增加 Worker Runtime Benchmark：Task-only、Interactive-only、混合负载、General Lane 饱和。
- [x] 为 Benchmark 输出 `ns/op`、`B/op`、`allocs/op`；数据库路径额外输出 `statements/op`。
- [x] 将 Performance Workflow 改成可由发布门禁调用的 `workflow_call`，保留手动运行入口。
- [x] 仅在固定性能 Runner 上比较同机 baseline/candidate，禁止跨机器比较。
- [x] 上传机器可读报告，并在缺样本、Runner 不一致或 Benchmark 缺失时 fail closed。
- [x] 对执行、调度、持久化相关路径的变更强制运行门禁；普通文档改动不触发。

验收标准：

- [x] Effect DAG 与 Worker Runtime 都进入 `docs/benchmarks/agent-performance-gate-profile-v1.json`。
- [x] 任何超过冻结阈值的延迟、分配或 SQL 放大都会使门禁失败。
- [x] 门禁结果绑定 baseline/candidate commit，报告可重复解析。

### PRD-003 · P0 · PostgreSQL 中断与不确定提交恢复

根本问题：当前进程崩溃覆盖已经较完整，剩余风险集中在数据库连接断开、提交结果未知和数据库短暂不可用。仅重复增加内存级 Fault Injection 不能证明这些边界。

实现范围：

- [x] Claim 事务执行期间中断 PostgreSQL 连接，验证没有重复所有者。
- [x] Heartbeat 续租期间短暂中断连接，验证有界重试、超时和 Fence 行为。
- [x] 模拟 Commit 已成功但客户端未收到响应，按持久化事实恢复而不是重复 Decision。
- 延期：生产 Outbox 投递启用后，按实际消息合同验证 settlement 响应丢失和消费去重。现有实现提供持久化及 PostgreSQL Claim/Settle Store，尚未装配生产发布或消费链路。
- [x] 在外部 Tool 已完成但回执未落库时重启 Worker，验证进入 Reconciliation。
- [x] 在等待审批、等待确认状态下重启服务，验证等待事实和授权边界不丢失。
- [x] 重启本地 PostgreSQL 后启动同版本 Worker，验证 Ready、Running、Retry Scheduled 和 Stale Lease Run 均安全收敛。

#### 2026-12-11 PostgreSQL 连接中断第一阶段结论

- 真实 PostgreSQL Claim 事务在更新 Run 时由另一连接执行 `pg_terminate_backend`，生产重试路径恢复后只产生一个 Lease owner、Fence 只增加一次、`run.started` 只落一条；第二个 Worker 无法重复领取。
- Heartbeat 更新在相同传输中断下注入失败，有限重试后仍由原 owner 持有同一 Fence，Lease 到期时间单调延长，没有把续租失败误判为接管。
- 真实 PostgreSQL 协议代理已覆盖“服务端完成 `COMMIT`、客户端收不到响应”的未知提交边界。原根因是 ORM PostgreSQL Profile 只识别 SQLSTATE，`pgx` 返回的 `ErrConnClosed` 被归为普通未知错误，Harness 因此不会重读持久化事实。现在 PostgreSQL Engine 只在数据库实现层补充传输错误分类；Harness 重试后命中同 revision、同 digest 的持久化提交并返回 exact replay，Journal 和 Outbox 均保持单行。
- 外部 Tool 已完成、Effect 回执尚未落库时的真实子进程 `SIGKILL` 测试已按当前服务装配重新通过。新 Worker 接管后保留原始幂等键，只执行一次 Reconciliation，不重复外部写；最终只有一个 succeeded write Effect 和一条业务结果，并生成可选的结构化 JSON 证据。
- Task approval 在丢弃旧 Repository/Service 对象并从同一数据库重建后，仍保留同一 pending proposal；Conversation confirmation 在用户尚未响应时关闭并重建 Service，interaction ID、revision、arguments hash 和冻结操作集合保持不变，伪造批准继续被拒绝，批准后的再次重启也不能扩大授权范围。
- 本地唯一 `domainry-agent-pg` 容器已通过显式 opt-in 的真实重启演练。独立测试 Schema 中的 Ready、有效 Running Lease、Retry Scheduled 和 Stale Lease 四类 Conversation Run 均由相同 HarnessSpec digest 的 Worker 安全收敛；Stale Lease 立即接管，有效 Running Lease 未被提前抢占且只在到期后接管，两者 Fence 都只增加一次，Retry Run 保留原失败尝试。不同 Worker topology 会改变能力 digest 并被启动校验拒绝，演练没有绕过同版本约束。
- 以上覆盖 Claim、Heartbeat、Harness Commit、外部 Tool Reconciliation、等待态重启和数据库整体重启六个检查点。生产 Outbox 消费去重和逐检查点统一结构化报告列入后续发布验收。

验收标准：

- [x] 提交响应丢失测试验证 Kernel revision、digest、Journal 和 Outbox 单次持久化。物理 Projection、Effect 与业务状态另由相应原子提交及崩溃恢复测试验证。
- [x] 不确定外部写进入 Reconciliation，通过原幂等键确认结果，外部写只执行一次。
- [x] 旧 Worker 在 Lease 被接管后提交会被 Fence 拒绝。
- 延期：为每个检查点补齐全部投影断言和统一的原始结构化证据。短时数据库重启的报告和 schema 清理结果已在 PRD-006 固定。

主要位置：

- `cmd/domainry-agent/recovery_process_test.go`
- `internal/execution/lease_heartbeat.go`
- `internal/infrastructure/persistence/database/agent/harness_commit_store.go`
- `internal/infrastructure/persistence/database/agent/harness_outbox_store.go`

### PRD-004 · P1 · 生产监控缺口收口

根本问题：现有监控已覆盖 Run、Effect、Model、Tool、Scheduler、Drain 和总 Worker 容量，但不能直接回答 Claim 是否变慢、哪条 Worker Lane 饱和、数据库是否在锁或连接池上排队。

实现范围：

- [x] 输出 Ready Queue Claim P50/P95/P99。
- [x] 输出 General/Interactive Lane 的配置容量、活跃数、排队数和饱和率。
- [x] 输出 PostgreSQL 锁等待数量、最长等待和连接池等待时间。
- [x] 输出 Lease Lost Rate、Takeover Count 和 Recovery Latency。
- [x] 输出 Projection Drift 与 Reconciliation Backlog，维度必须有固定基数。
- [x] 为新增指标增加 OpenMetrics 文本测试和物理数据来源测试。

#### 2026-12-11 PRD-004 生产监控结论

- `domainry_agent_worker_lane` 以固定的 `general|interactive` Lane 和 `capacity|active|queued|saturation` Metric 输出，不携带 Tenant、Run、用户或 Source 名称。
- Capacity 来自不可变 Worker topology；Active 在真实执行/恢复临界区进入与退出时按 Lane 记账；Queued 读取上限固定为 16,384 的本地 wake channel。持久化 Ready Queue 继续由数据库监控负责，两者没有混成一个含糊的队列数字。
- 阻塞执行测试已证明 General/Interactive 各自独立统计活跃与排队，OpenMetrics 文本测试固定了两条 Lane 的容量、活跃、排队和饱和率输出。PRD-004 的其他指标仍未完成。
- `domainry_agent_database` 现在输出进程本地连接池的 max/open/in-use/idle、累计 wait count/wait duration，以及 PostgreSQL 数据库级 lock waiter 数量和最长等待。连接池数据直接来自 `sql.DB.Stats()`；锁等待由 PostgreSQL Engine 的可选 `DatabaseRuntimeObserver` 从 `pg_stat_activity` 聚合，Repository 不按数据库名称分支，SQLite/MySQL 也不提供伪锁指标。
- PostgreSQL 物理来源测试同时制造真实行锁阻塞和真实连接池排队，证明指标不是静态配置值；OpenMetrics 文本测试固定了锁与池等待输出，所有标签均为固定 Metric 名称。
- `domainry_agent_ready_queue_claim` 统计参数校验通过后，一次完整生产 Claim 调用从进入到返回的耗时，包含连接池等待、事务、容量守卫和瞬态重试；合法的空 Claim 也计入，因为它同样消耗数据库资源。`all|task|conversation|interactive` 是四个固定 Kind，每个实际 Run Kind 只保留进程内最近 `2,048` 个样本，不写数据库、不扫描 Payload，也不会随运行时间无限增长。
- 该生产指标刻意命名为 `call_latency_ms`，与容量 Runner 只观察 `SKIP LOCKED` 候选 SELECT 的 `claim_latency` 不混用，二者不能直接比较。物理来源测试实际执行 Task 四条（含跨租户恢复 Worker）、Conversation 一条、Interactive 两条生产 Claim 入口并验证共享窗口，OpenMetrics 文本测试固定了 samples 和 P50/P95/P99 输出。
- `domainry_agent_lease` 以固定的 `all|task|conversation|interactive` Kind 输出进程生命周期 Heartbeat 总数/错误数、数据库 fence/CAS 明确确认的 Lease Lost 总数与比率、成功 Takeover 总数，以及最近 `2,048` 个 Takeover 的 Recovery P50/P95/P99。Heartbeat 数据库错误单独计数，不猜成 Lease Lost；正常 Retry resume 没有旧 owner/过期 lease，也不会被 `run.started.recovered` 误报成 Takeover。
- Takeover 和 Recovery Latency 直接在成功 Claim 的提交边界读取旧 `lease_owner`/`lease_expires_at`：只有旧 owner 非空且 lease 已过期才计数，Latency 是成功接管时间减旧 lease 到期时间。物理来源测试分别覆盖 PostgreSQL Task、数据库重开后的 Conversation、SQLite Interactive 的真实接管与旧 fence Heartbeat 拒绝；OpenMetrics 文本测试固定了所有新指标的低基数输出。
- `domainry_agent_projection_drift` 只审计 `_agent_runs` 热列，固定输出 `run|identity|lease|kernel_state`：`run` 是异常 Run 去重并集，其他三类分别检查 Run/Harness 身份组合、产品与 Kernel lease/fence、一致的 Kernel status/step/attempt/wait/retry 坐标。测试同时破坏冷 `payload_json`/`kernel_state_json` 后仍能输出 Drift，证明监控没有通过反序列化冷 Payload 做全表审计。
- `domainry_agent_reconciliation_backlog` 固定输出 `kernel_run|task_delivery|effect` 三个持久化队列；三者可能描述同一事故的不同责任，所以不制造会重复计数的总和。物理测试覆盖 Uncertain Effect 进入/离开 Kernel reconciliation，以及 Task callback pending/delivered 的积压变化。
- Runtime State、Projection Drift 和 Run Reconciliation 合并在同一个热列聚合 SQL 中。PostgreSQL 物理计划测试证明空表和 100 行均只执行一个 SQL 阶段，`EXPLAIN (FORMAT JSON)` 是一次 Aggregate + 一次 `_agent_runs` 顺序扫描，且生成 SQL 不包含 `payload_json`、`kernel_state_json` 或 `harness_envelope_json`。这里需要全量统计当前 Drift，并不存在可缩小数据集的选择性条件；强迫走宽覆盖索引只会增加写放大且仍需读完全部索引项，所以保留顺序扫描是明确的计划结论，不伪装成索引优化。

验收标准：

- [x] Dashboard 所需指标全部来自持久化事实或 Runtime 有界计数，不扫描冷 Payload。
- [x] 指标标签不包含 Tenant、Run、用户或其他无界身份。
- [x] 监控查询有固定 SQL 阶段和索引计划证明。

### PRD-005 · P1 · Application 依赖和复杂度收敛

当前基线：

- `internal/application` 单包包含 332 个 Go 文件、68,941 行（包含测试）。
- 生产包有 58 个直接 Import。
- `conversationUseCaseState` 有 44 个字段。
- `conversationExecutionUseCasesDependencies`、`conversationToolUseCasesDependencies`、`conversationTaskUseCasesDependencies` 当前分别有 56、39、32 个直接成员；展开本包嵌入接口后分别有 59、39、33 个方法。

根本问题：上一阶段解决了 Use Case 跨角色访问全部能力的问题，但角色级接口仍然过大，Composition Graph 和 State 仍承担过多装配责任。这里是复杂度问题，不是上一阶段依赖隔离失效。

实现范围：

- [x] 增加可重复的包级 Fan-in、Fan-out、接口成员数、构造依赖数和文件/代码量基线报告。
- [x] 先按执行状态、模型调用、工具执行、来源授权、生命周期五类能力拆分 Execution 依赖。
- [x] 再按同样原则收敛 Tool 和 Task 依赖，禁止重新注入完整 Composition Graph。
- [x] 只移动依赖方向已经稳定的叶子能力；如果会制造 Import Cycle，则先在原包内形成明确组件边界。
- [x] 为每个拆分增加架构约束测试，防止 Use Case 重新持有 Facade、Peer Use Case 或完整 Graph。

#### 2026-12-11 Application 架构基线

- `cmd/domainry-agent-architecture-report` 直接解析当前模块 Go 源码并输出确定性 JSON；`source_sha256` 绑定参与分析的源码路径和内容，不依赖手工统计或本机编译缓存。
- 包级 `fan_out` 是生产文件的去重直接 Import 数；`local_fan_in`/`local_fan_out` 只统计当前模块包之间的边。测试文件计入文件数和代码行，但不会污染生产依赖图、接口或构造依赖。
- 接口同时记录直接成员和递归展开的本包方法，防止把 56 项大接口改写成若干嵌入接口后制造虚假的复杂度下降；构造依赖按生产构造函数的显式入参数量计算；命名 Struct 字段数用于持续观察共享 State。
- 本次机器可读基线为 `docs/benchmarks/domainry-agent-application-architecture-baseline-2026-12-11.json`，覆盖 55 个包。`internal/application` 的生产/测试文件为 `195/137`、生产/测试行数为 `48,052/20,889`、直接 Import 为 `58`、本模块 Fan-in/Fan-out 均为 `12`。最大构造依赖是 `newConversationPlanInputBatch=9`。
- Execution 不再持有 56 项聚合接口，改为显式持有 `state=12`、`model=12`、`tool=7`、`source_authorization=19`、`lifecycle=4` 五个互不重叠的 Port。原聚合接口嵌入的 Terminal/Authorized Result 共 7 项里有 4 项是 Execution 自身方法，现由 Execution 直接满足窄策略接口，不再通过 Composition Graph 把自己反向注入自己。
- 架构测试固定五个 Port 的显式持有、每类最多 20 项、54 项外部能力不得跨类重复，并禁止 Port 暴露 Facade、Peer Use Case 或完整 Graph；Composition 逐项绑定五个 Port，缺少任意一项都会失败。
- Task 的 32 项聚合接口展开后实际是 33 个外部方法，现拆为 `state=6`、`content=3`、`execution=10`、`authorization=12`、`lifecycle=2` 五个互不重叠的 Port。原先四个批处理入口不再转交聚合 Graph 接口，而由 Task 自身按各批处理的窄接口满足依赖；同一套架构约束固定显式 Port、成员上限、方法唯一归属和 Composition 完整绑定。
- Tool 原 39 项接口中有 4 项是 Tool 自身方法，另有 Options、Repository、Protocols、RepositoryCapabilities、ModelAdmissions 5 项已经由共享编译 State 直接提供，却仍绕 Graph 重复注入；去除这 9 项后，30 个真实外部能力拆为 `state=4`、`model=9`、`execution=10`、`authorization=4`、`lifecycle=3`。Effect Host、Model/Memory/Code/Coding Handler 和五类 Execution Adapter 不再持有 Tool 聚合口，分别使用 1–11 项的局部窄接口；生产代码中旧 Execution/Task/Tool 聚合接口已全部删除。
- 没有为拆分新建 Application 子包或反转依赖方向；当前能力之间仍有大量包内互调，强行搬包会制造 Cycle，因此先在原包形成可由架构测试识别的组件边界。`conversationUseCaseState` 继续保持 44 字段且增加“不允许增长”的门禁，新增业务能力必须进入明确 Port 或内聚组件。

验收标准：

- [x] Execution、Tool、Task 的具体工作流只接收实际调用的 Port。
- [x] `conversationUseCaseState` 不再作为新增业务能力的默认存放位置。
- [x] 不以文件行数下降作为唯一成功标准；行为、恢复、授权和批处理测试必须保持不变。

### PRD-006 · P1 · 本机短时恢复验收

本轮口径为 45 秒的固定混合负载及一次真实 PostgreSQL 重启。24 小时测试已按用户要求停止，长期趋势留待发布前复测。

#### 2026-12-11 本机验收证据

- 已将容量 Runner 扩展为同一 Module、Runtime、PostgreSQL Schema 的长生命周期波次执行；首波保留 General Lane 饱和和 Interactive 保留通道证明，后续波次不重建 Schema，避免把 PostgreSQL Catalog/WAL 压力误当成业务长稳结果。
- 本机流量配置为 16 Worker、8 个数据库连接、每波 1,000 Run、70% Task / 29% Conversation / 1% Interactive、Provider 延迟 100ms。短测每波之间空闲 15 秒、每 5 秒采样。24 小时配置的空闲间隔为 5 分钟、采样间隔为 1 分钟。
- Runner 在第一波执行期间真实重启现有 `domainry-agent-pg`，并区分生产查询错误和测试 Observer 的旧连接重连；Observer 只重试明确的连接中断错误，SQL 语义错误仍立即失败。
- 12 秒节奏化演练完成 5 波、500 个 Run，数据库重启产生 8 个预期查询错误，最终重复 Claim、丢 Run、旧 Lease、未结 Effect、Outbox 和 Reconciliation 均为 `0`，连接占用归零且临时 Schema 已确认删除。相同入口的 Race 演练通过。短测证据：`/tmp/domainry-agent-prd006-soak-paced-smoke-2.json` 与 `/tmp/domainry-agent-prd006-soak-race-smoke.json`；它们只证明 Runner 可用，不替代 24 小时验收。
- Claim 延迟证据改为固定容量环形窗口，长跑期间总计数仍完整但样本内存不再随 Run 数增长；长跑锁观察频率由短容量测试的 10ms 调整为 1s，避免 Observer 自身在 24 小时内制造数百万次额外数据库查询。
- 第一次正式 24 小时启动在首波 31 秒即失败并保留原始证据：数据库重启时一个 Interactive HTTP 请求返回 `500`，但数据库中 1,000 个 Durable Run 已全部终态，Provider Start 数也完整；Runner 当时把传输层失败直接当成 Run 最终失败并提前关闭，关闭时仍有 9 个 Reconciliation 积压。失败证据：`docs/benchmarks/agent-production-candidate-soak-24h-w16-c8-r1000-d100ms-2026-12-11-9217316-failed-transport-boundary.json`。
- Runner 单独记录 Interactive 请求错误。首波发生预期数据库中断时，继续验证 Durable Run 和积压。后续正常波次的任何请求错误均判为失败。
- 候选源码 `5c5b7108d6b0dd1e5ea10033248d3d9777fac337` 的短测用时 47.7 秒，完成 3 波、3,000 个 Run，捕获 8 个预期的 PostgreSQL `57P01`。Interactive 请求错误、重复 Claim、丢 Run、过期 Lease、未结 Effect、Outbox、Reconciliation、尾部连接占用均为 `0`。证据包含 11 个快照及临时 schema 已删除的确认。[短测 JSON](benchmarks/agent-production-candidate-soak-short-2026-12-11-5c5b710.json)
- 同一候选源码的 10 项定向回归通过，覆盖并发领取唯一性、Claim/Heartbeat 断连、未知 Commit、旧 Fence 拒绝、Task/Conversation 原子提交、外部写 Reconciliation 和 PostgreSQL 在途读取 Drain。
- 已停止的长测运行约 1 小时 42 分钟。退出前一致性快照确认 20,000 个 Run 全部成功终态，Outbox、Reconciliation、未结 Effect 和过期 Lease 为 `0`。测试进程退出后已删除该轮专用 schema，原 PostgreSQL 容器仍健康。[停止快照](benchmarks/agent-production-candidate-soak-2026-12-11-5c5b710-stopped.json)

实现范围：

- [x] 在同一个本地 PostgreSQL schema 和 Runtime 上运行短时混合负载，覆盖正常流量、General Lane 饱和、真实数据库重启、恢复和 Drain。
- [x] 采集 Heap、Goroutine、数据库连接、锁等待、表/索引尺寸、WAL、Outbox、Reconciliation 和吞吐量，输出绑定源码与环境的 JSON。

验收标准：

- [x] 短测全部 Run 成功终态，完整性检查通过，恢复后积压归零，Drain 完成。
- [x] 结束后确认测试进程及对应临时 schema 均已清理。
- 延期：连续 24 小时采样并验收 Goroutine、Heap、WAL/Run 和 Schema bytes/Run 的长期趋势。

## 执行顺序

1. `PRD-001`：先建立真实混合负载和容量证据。
2. `PRD-002`：把容量证据转成自动回归门禁。
3. `PRD-003`：补数据库中断和不确定提交恢复。
4. `PRD-004`：让上述风险在生产指标中可见。
5. `PRD-005`：基于复杂度报告进行定向拆分。
6. `PRD-006`：以短时重启演练完成本机候选验收。

## 明确暂不实施

- [ ] `BLOCKED` Ready Queue 调度锁分片：只有当 `PRD-001` 证明目标负载下调度时钟成为主要瓶颈时才设计。
- [ ] `BLOCKED` Redis 分布式锁：PostgreSQL 仍是 Run、Lease、Fence、Journal 和业务 Projection 的唯一事务事实源。
- [ ] `BLOCKED` Kafka、Temporal 或新增微服务：当前没有证据证明数据库队列或现有 Durable Runtime 无法满足目标。
- [ ] `BLOCKED` 旧 Worker/新 Worker 兼容矩阵：产品尚未上线，不做历史兼容和迁移；只验证同版本重启、Drain 和当前 Release Digest 门禁。
- [ ] `BLOCKED` 72/168 小时 Soak：先完成一次合格的 24 小时混合负载 Soak。
- [ ] `BLOCKED` 全量搬迁 `internal/application`：先完成依赖基线和叶子能力拆分，避免制造 Import Cycle。

## 发布前待办

本轮本机验收与正式发布分开记录。现有容量失败与长稳停止的证据保留。

- [ ] 发布环境复测目标容量。尤其确认 64/128 Worker 配置的 10,000 Run 完成期限与连接池/锁等待。
- [ ] 发布候选提交上线前跑完整 PostgreSQL 测试、Race、Vet、Build 和固定 Runner 性能门禁。发布证据绑定同一源码与依赖版本。
- [ ] 完成连续 24 小时 Soak，确认长期资源增长、恢复和最终清理。
- [ ] 完善故障检查点的投影断言和结构化证据。生产 Outbox 投递与消费启用后验收该链路的端到端去重。
