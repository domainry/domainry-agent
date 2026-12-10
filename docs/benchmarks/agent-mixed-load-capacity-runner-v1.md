# Domainry Agent 混合负载容量 Runner v1

这个 Runner 用同一个真实 PostgreSQL schema 同时执行 Task、Conversation 和 Interactive Run，并把容量与完整性证据写成 JSON。它使用 `capacity` build tag，普通单元测试不会误跑 1,000/10,000 Run 的容量矩阵。

## 运行前提

- 使用当前代码要求的 PostgreSQL 测试 DSN：`DOMAINRY_TEST_POSTGRES_DSN`。
- 正式 profile 必须设置绝对路径 `AGENT_CAPACITY_EVIDENCE`。
- 正式 profile 必须设置完整源码提交 `AGENT_CAPACITY_SOURCE_COMMIT`，且 `AGENT_CAPACITY_SOURCE_MODIFIED` 不能为 `true`。否则 Runner fail closed，避免脏工作区结果被当成冻结基线。
- Worker 仅支持 `2..128`；Production Readiness 第一档矩阵固定为 `16/64/128` Worker 与 `1,000/10,000` Run。

## 参数

| 环境变量 | 默认值 | 约束 |
| --- | ---: | --- |
| `AGENT_CAPACITY_WORKERS` | `16` | `2..128` |
| `AGENT_CAPACITY_DATABASE_CONNECTIONS` | `8` | `1..128`；写入 JSON，连接池实验不得再修改源码 |
| `AGENT_CAPACITY_RUNS` | `1000` | `workers+2..10000` |
| `AGENT_CAPACITY_TASK_PERCENT` | `70` | 三类比例均为正数且合计 `100` |
| `AGENT_CAPACITY_CONVERSATION_PERCENT` | `29` | 同上 |
| `AGENT_CAPACITY_INTERACTIVE_PERCENT` | `1` | 同上 |
| `AGENT_CAPACITY_PROVIDER_DELAY` | `100ms` | 只接受 `100ms`、`1s`、`10s` |
| `AGENT_CAPACITY_ADMISSION_TIMEOUT` | `30s + 25ms × runs` | 入库阶段独立安全上限，可显式覆盖为正 duration |
| `AGENT_CAPACITY_TIMEOUT` | 自动计算 | Provider gate 释放后的执行/Drain 上限，可显式覆盖为正 duration |
| `AGENT_CAPACITY_VERBOSE` | `false` | `true` 时保留运行日志 |

入口：

```bash
go test -tags=capacity ./internal/integration -run '^TestPostgreSQLMixedRunCapacity$' -count=1 -v
```

## 证据边界

JSON 记录源码、Go/PostgreSQL/CPU、负载比例、Worker Lane 拓扑、Claim 与 Interactive 延迟分位数、吞吐、SQL/Run、WAL/Run、连接池等待、数据库锁等待、Goroutine、Heap、Effect 和一致性结果。

Task、Interactive 与 Conversation 原先使用了不同的 Model Effect 并发装配：Conversation 按 Worker 数配置，Task 和 Interactive 却固定使用通用默认值 `4`。当目标并发大于 4 时，额外调用会被内部资源池判为可重试失败，无法形成目标 Worker 容量。当前 Module Assembly 已把 Task 和 Interactive 的既有 Model Effect 资源池容量绑定为 `runtime_workers`；JSON 通过 `task_model_effect_capacity` 和 `interactive_model_effect_capacity` 固化这个事实。这里没有取消资源池，也没有引入另一套锁。

Conversation 的生产上限是单用户最多排队 1,000 个 Run。10,000 Run profile 会按 `conversation_users=ceil(conversation_runs/1000)` 确定性分布到同一 Tenant 的多个用户，而不是放宽现有单用户保护；Tenant 队列上限按本次总 Run 数配置。

负载驱动不替服务重试数据库错误：任何泄漏到 Task Start、Conversation Create/Send 或 Interactive HTTP 的 `40001` 都直接使 profile 失败。所有 SQLSTATE 和对应 SQL 形状仍由 tracer 写入 `transient_query_retries` 与 bounded samples。

Runner 在 General Worker 被受控长 Task 占满时注入 Interactive 请求，并验证 Interactive Provider 在释放 General Provider gate 前已经开始。这个检查证明真实模块路径没有被 General 长任务阻塞。`RunExecutionRuntime` 的“保留 1 个 Interactive Worker”拓扑与隔离语义由 `TestRunExecutionRuntimeReservesInteractiveLaneFromLongTasks` 单独做确定性机制证明；容量 JSON 同时记录 `general_workers=workers-1` 和 `reserved_interactive_workers=1`，不把 HTTP 路径伪装成 Runtime Worker 调度来源。

Ready Queue 固定单次 Claim 语句预算由 PostgreSQL acceptance test 的 `statementsPerClaim` 断言负责；容量 JSON 记录所有候选 Claim 尝试、成功候选行和空轮询造成的尝试/成功比。两者含义不同，不能用轮询比值冒充单次事务 SQL 预算。

2026-12-10 的首轮 `16 Worker / 10,000 Run / 100ms` 失败样本定位出真实写放大：旧 Ready Queue 在持有 queue clock 行锁后，每 30 秒批量更新所有老 Run 的 `priority/priority_aged_at`。隔离诊断中，同租户 10,000 条 Task 的一次 aging 改写耗时约 `985ms`、产生约 `29.8MB WAL`；这段时间所有同队列 Claim 都只能等待。当前生产模型没有任何业务入口写入 Run priority，三类 Run 都从 `0` 开始，所谓 priority 只由 aging 自己制造；跨 Tenant/User 公平已经由 scheduler scope 轮转负责，同一 scope 内由 `ready_at/created_at/run_id` 提供稳定 FIFO。因此最终 schema 和 Claim 路径已删除 `priority`、`priority_aged_at`、批量 aging 及两个无效索引，不增加 Redis、后台维护线程或另一份调度事实。Conversation Claim 固定预算由 13 降为 12 statements。

修复 aging 后的第二个 10,000 Run 失败样本证明 Runner 原先把两个不同阶段错误地共用一个超时：Provider gate 持续关闭期间，先并发写入近 10,000 条积压 Run；这一入库阶段消耗约 130 秒，却同时侵占 Worker Drain 的 182 秒上限和早期 Task Deadline，释放 Provider 后只剩约 52 秒，观测到的约 3,355 个终态恰好是剩余时间内的正常吞吐。当前 JSON 分别记录 `admission_elapsed_seconds`、`execution_elapsed_seconds` 和端到端 `elapsed_seconds`；`AGENT_CAPACITY_ADMISSION_TIMEOUT` 只约束建队列，`AGENT_CAPACITY_TIMEOUT` 从 Provider gate 释放时开始约束 Worker 执行。`throughput_runs_per_second` 只以执行阶段计时，避免把造测试数据的耗时冒充 Worker 吞吐；Task Deadline 同时覆盖两段上限。

分段计时后的第三个 10,000 Run 失败样本进一步证明，真实入库只需约 `13.3s`，完整 `182s` 执行阶段只完成 3,762 条，Claim P95 约 `104.8ms`。源码路径显示，普通 Task Worker 已经拿到明确 `tenant_id`，却仍把该 Tenant 的所有候选 Run JOIN 到同一个 tenant fairness scope 后整体排序；fairness 值在这个查询里是常量，不能改变选择结果，只会让每次 Claim 随同租户 backlog 变宽。当前 tenant-local Task/Interactive Claim 直接按 `ready_at/created_at/run_id` 走 FIFO；只有全局跨 Tenant 恢复继续使用 scope fairness。对应 Task 索引也按 FIFO 顺序重排，4,000 条同租户 backlog 的 PostgreSQL 计划从 Bitmap/Sort 收敛为 `Index Scan + Limit`，约 `0.012ms`、4 shared blocks。

随后调用链核对确认 Runtime 实际使用的是全局 `ClaimNextAgentTaskRunForWorker`。旧全局查询仍让同一 Tenant 的每条 Run 重复参与 fairness 排序，因此 tenant-local 优化不是最终根因闭环。当前全局 Claim 在同一个 queue clock 事务内先从 `_worker_scopes` 选择下一个确有 eligible Run 的公平 Tenant，再在该 Tenant 内索引领取 FIFO 首项并推进 scope sequence；公平粒度回到业务实际的 Tenant，而不是 Run。系统 Claim 因此保持固定 14 statements。3000 Run 诊断中，执行吞吐从约 `60.9` 提升到 `81.3 Run/s`，Claim P95 从约 `17.5ms` 降到 `8.5ms`，连接池累计等待从约 `115s` 降到 `50s`，最长锁等待从约 `392ms` 降到 `108ms`。

同源码、同机器的后续 3000 Run 重复测试证明上述 `81.3 Run/s` 不是稳定基线：已提交版本复跑为 `60.3 Run/s`，并出现 `178` 次 PostgreSQL `40001`。Tracer 把失败 SQL 定位到 Task 终态后的 `SaveTerminalOverride`；同文件的 Heartbeat、Running、Approval、Terminal Override 和 Operator Transition 已有 `run_id + status/revision` 或 `lease owner/token` 物理 CAS，却仍使用 `SERIALIZABLE`，导致独立 Run 仅因更新相同索引页产生 SSI 冲突。当前这些单行 Task 转换统一使用 `READ COMMITTED`，CAS、Fence 和同事务 Operator Action 不变。相同 3000 Run 复测中 `40001` 从 `178` 降为 `0`，吞吐为 `62.0 Run/s`，丢 Run、重复 Claim、陈旧 Lease、未结算 Effect 和意外业务 Effect 全部为 `0`。这只关闭事务冲突根因，不能替代干净提交上的正式 1,000/10,000 Run 验收。

每次测试创建独立临时 schema，并由测试清理函数删除。失败证据也会先写 JSON；不得删除失败样本后只保留重跑成功结果。

成功、超时和中途失败共用同一个 evidence finalizer：停止 Runtime 后统一采集 Run 状态、Provider 启动数、SQL/`40001`、连接池、锁等待、WAL、Goroutine、Heap 和完整性结果。失败报告不得以提前返回为由留下全零指标。
