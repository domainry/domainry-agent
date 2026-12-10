# Domainry Agent 生产就绪 TODO

基线日期：2026-12-10  
基线提交：`839754c1fd99a43707495b1e3cf172d09e0034fa`  
目标：不再增加新的架构概念，围绕容量边界、故障恢复、生产监控和 Application 收敛完成上线前验收。

## 状态说明

- `[x]` 已由当前源码和测试覆盖，不重复建设。
- `[ ]` 下一阶段需要完成。
- `BLOCKED` 只表示依赖前置数据，不表示通过猜测直接实施。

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

## 下一里程碑：Production Readiness Gate v1

进度：`0/6`

### PRD-001 · P0 · 混合负载容量 Runner

根本问题：当前 Ready Queue、Kernel Commit 和 Worker Lane 分别有测试，但缺少 Task、Conversation、Interactive、Effect 同时运行时的容量边界。没有这组数据，无法判断是否需要调度锁分片或进一步拆分资源池。

实现范围：

- [ ] 使用可控制延迟的本地 Mock Provider，支持 `100ms`、`1s`、`10s` 三档响应时间。
- [ ] 同时产生 Task、Conversation 和 Interactive Run，允许配置各类负载比例。
- [ ] 第一档矩阵：16/64/128 Worker，1,000/10,000 排队 Run。
- [ ] 在 General Lane 被长 Task 占满时持续注入 Interactive Run。
- [ ] 输出结构化 JSON 证据，不以终端日志作为唯一结果。
- [ ] 记录 Ready Queue Claim P50/P95/P99、Interactive 入队到执行 P50/P95/P99、吞吐量、SQL/Run、WAL/Run、连接池等待、数据库锁等待、Goroutine 和 Heap。
- [ ] 所有结果绑定源码提交、Go 版本、PostgreSQL 版本、CPU、Worker 数和负载参数。

验收标准：

- [ ] 重复 Claim、任务丢失、旧 Fence 提交、错误业务副作用均为 `0`。
- [ ] General Lane 饱和时 Interactive 仍由保留 Lane 启动，不能排在长 Task 后面。
- [ ] 1,000 与 10,000 排队 Run 下单次 Claim 的 SQL 数保持固定。
- [ ] 无数据库死锁、无无界 Goroutine/Heap 增长、无连接池永久等待。
- [ ] 首次固定 Runner 结果冻结为容量基线；后续不得通过放宽阈值掩盖回归。

主要位置：

- `internal/application/run_execution_runtime.go`
- `internal/infrastructure/persistence/database/agent/harness_postgres_acceptance_test.go`
- `internal/infrastructure/persistence/database/agent/harness_postgres_soak_test.go`

### PRD-002 · P0 · Effect/Worker Benchmark 与自动性能门禁

根本问题：`.github/workflows/performance.yml` 目前只有手动 `workflow_dispatch`。现有门禁覆盖 Kernel、Model Context、Provider Projection、Harness Commit 和 Ready Queue，但没有 Effect DAG 和混合 Worker Runtime，因此不能自动阻止本轮新增路径发生性能回退。

实现范围：

- [ ] 增加 Effect DAG Benchmark：独立读、冲突写、依赖链、宽 DAG、批处理 Handler。
- [ ] 增加 Worker Runtime Benchmark：Task-only、Interactive-only、混合负载、General Lane 饱和。
- [ ] 为 Benchmark 输出 `ns/op`、`B/op`、`allocs/op`；数据库路径额外输出 `statements/op`。
- [ ] 将 Performance Workflow 改成可由发布门禁调用的 `workflow_call`，保留手动运行入口。
- [ ] 仅在固定性能 Runner 上比较同机 baseline/candidate，禁止跨机器比较。
- [ ] 上传机器可读报告，并在缺样本、Runner 不一致或 Benchmark 缺失时 fail closed。
- [ ] 对执行、调度、持久化相关路径的变更强制运行门禁；普通文档改动不触发。

验收标准：

- [ ] Effect DAG 与 Worker Runtime 都进入 `docs/benchmarks/agent-performance-gate-profile-v1.json`。
- [ ] 任何超过冻结阈值的延迟、分配或 SQL 放大都会使门禁失败。
- [ ] 门禁结果绑定 baseline/candidate commit，报告可重复解析。

### PRD-003 · P0 · PostgreSQL 中断与不确定提交恢复

根本问题：当前进程崩溃覆盖已经较完整，剩余风险集中在数据库连接断开、提交结果未知和数据库短暂不可用。仅重复增加内存级 Fault Injection 不能证明这些边界。

实现范围：

- [ ] Claim 事务执行期间中断 PostgreSQL 连接，验证没有重复所有者。
- [ ] Heartbeat 续租期间短暂中断连接，验证有界重试、超时和 Fence 行为。
- [ ] 模拟 Commit 已成功但客户端未收到响应，按持久化事实恢复而不是重复 Decision。
- [ ] 模拟 Outbox settlement 响应丢失，验证重复投递不重复业务结果。
- [ ] 在外部 Tool 已完成但回执未落库时重启 Worker，验证进入 Reconciliation。
- [ ] 在等待审批、等待确认状态下重启服务，验证等待事实和授权边界不丢失。
- [ ] 重启本地 PostgreSQL 后启动同版本 Worker，验证 Ready、Running、Retry Scheduled 和 Stale Lease Run 均安全收敛。

验收标准：

- [ ] 每个检查点均验证 Kernel、物理 Projection、冷 JSON、Journal、Effect、Outbox 和业务 Projection 的一致性。
- [ ] 不确定外部写不得伪装成失败后直接重试。
- [ ] 旧 Worker 在 Lease 被接管后无法提交。
- [ ] 所有故障测试产生结构化恢复证据，并在结束后清理测试 Schema。

主要位置：

- `cmd/domainry-agent/recovery_process_test.go`
- `internal/execution/lease_heartbeat.go`
- `internal/infrastructure/persistence/database/agent/harness_commit_store.go`
- `internal/infrastructure/persistence/database/agent/harness_outbox_store.go`

### PRD-004 · P1 · 生产监控缺口收口

根本问题：现有监控已覆盖 Run、Effect、Model、Tool、Scheduler、Drain 和总 Worker 容量，但不能直接回答 Claim 是否变慢、哪条 Worker Lane 饱和、数据库是否在锁或连接池上排队。

实现范围：

- [ ] 输出 Ready Queue Claim P50/P95/P99。
- [ ] 输出 General/Interactive Lane 的配置容量、活跃数、排队数和饱和率。
- [ ] 输出 PostgreSQL 锁等待数量、最长等待和连接池等待时间。
- [ ] 输出 Lease Lost Rate、Takeover Count 和 Recovery Latency。
- [ ] 输出 Projection Drift 与 Reconciliation Backlog，维度必须有固定基数。
- [ ] 为新增指标增加 OpenMetrics 文本测试和物理数据来源测试。

验收标准：

- [ ] Dashboard 所需指标全部来自持久化事实或 Runtime 有界计数，不扫描冷 Payload。
- [ ] 指标标签不包含 Tenant、Run、用户或其他无界身份。
- [ ] 监控查询有固定 SQL 阶段和索引计划证明。

### PRD-005 · P1 · Application 依赖和复杂度收敛

当前基线：

- `internal/application` 单包包含 327 个 Go 文件、约 67,725 行（包含测试）。
- 生产包有 58 个直接 Import。
- `conversationUseCaseState` 有 43 个字段。
- `conversationExecutionUseCasesDependencies`、`conversationToolUseCasesDependencies`、`conversationTaskUseCasesDependencies` 当前分别约有 56、39、32 个成员。

根本问题：上一阶段解决了 Use Case 跨角色访问全部能力的问题，但角色级接口仍然过大，Composition Graph 和 State 仍承担过多装配责任。这里是复杂度问题，不是上一阶段依赖隔离失效。

实现范围：

- [ ] 增加可重复的包级 Fan-in、Fan-out、接口成员数、构造依赖数和文件/代码量基线报告。
- [ ] 先按执行状态、模型调用、工具执行、来源授权、生命周期五类能力拆分 Execution 依赖。
- [ ] 再按同样原则收敛 Tool 和 Task 依赖，禁止重新注入完整 Composition Graph。
- [ ] 只移动依赖方向已经稳定的叶子能力；如果会制造 Import Cycle，则先在原包内形成明确组件边界。
- [ ] 为每个拆分增加架构约束测试，防止 Use Case 重新持有 Facade、Peer Use Case 或完整 Graph。

验收标准：

- [ ] Execution、Tool、Task 的具体工作流只接收实际调用的 Port。
- [ ] `conversationUseCaseState` 不再作为新增业务能力的默认存放位置。
- [ ] 不以文件行数下降作为唯一成功标准；行为、恢复、授权和批处理测试必须保持不变。

### PRD-006 · P1 · 24 小时生产候选 Soak

前置条件：`PRD-001` 至 `PRD-004` 全部通过。

实现范围：

- [ ] 使用同一个本地 PostgreSQL 和固定配置运行 24 小时混合负载。
- [ ] 覆盖正常流量、General Lane 饱和、短时数据库中断、恢复和 Drain。
- [ ] 按固定间隔采样 Heap、Goroutine、数据库连接、锁等待、表/索引尺寸、WAL、Outbox、Reconciliation 和吞吐量。
- [ ] 输出一份绑定源码与环境的机器可读证据。

验收标准：

- [ ] 无任务丢失、重复确定性副作用、死锁、无法收敛的 Lease 或 Drain 超时。
- [ ] Goroutine、Heap、WAL/Run、Schema bytes/Run 不出现加速发散。
- [ ] 恢复后积压能够回落到基线范围。
- [ ] 测试结束后没有残留临时 Schema、进程或额外数据库服务。

## 执行顺序

1. `PRD-001`：先建立真实混合负载和容量证据。
2. `PRD-002`：把容量证据转成自动回归门禁。
3. `PRD-003`：补数据库中断和不确定提交恢复。
4. `PRD-004`：让上述风险在生产指标中可见。
5. `PRD-005`：基于复杂度报告进行定向拆分。
6. `PRD-006`：以 24 小时 Soak 完成候选验收。

## 明确暂不实施

- [ ] `BLOCKED` Ready Queue 调度锁分片：只有当 `PRD-001` 证明目标负载下调度时钟成为主要瓶颈时才设计。
- [ ] `BLOCKED` Redis 分布式锁：PostgreSQL 仍是 Run、Lease、Fence、Journal 和业务 Projection 的唯一事务事实源。
- [ ] `BLOCKED` Kafka、Temporal 或新增微服务：当前没有证据证明数据库队列或现有 Durable Runtime 无法满足目标。
- [ ] `BLOCKED` 旧 Worker/新 Worker 兼容矩阵：产品尚未上线，不做历史兼容和迁移；只验证同版本重启、Drain 和当前 Release Digest 门禁。
- [ ] `BLOCKED` 72/168 小时 Soak：先完成一次合格的 24 小时混合负载 Soak。
- [ ] `BLOCKED` 全量搬迁 `internal/application`：先完成依赖基线和叶子能力拆分，避免制造 Import Cycle。

## 完成定义

Production Readiness Gate v1 只有在以下条件同时满足时才能关闭：

- [ ] 六项 PRD 全部完成并有机器可读证据。
- [ ] 完整 PostgreSQL 测试、Race 检查、Vet、Build 和固定 Runner 性能门禁全部通过。
- [ ] 24 小时 Soak 通过，且没有通过删除失败样本、放宽阈值或挑选重跑制造绿色结果。
- [ ] 所有证据绑定同一个候选源码提交及其依赖版本。
