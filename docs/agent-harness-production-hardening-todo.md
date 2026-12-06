# Agent Harness 生产化收口 TODO

> 更新时间：2026-12-06
>
> 当前阶段：架构改造后的生产化验证与收口
> 执行原则：按 P0 → P1 → P2 顺序推进；P0 未完成前，不继续扩展框架抽象。

## 0. 文档说明

原 `docs/agent-harness-architecture-optimization-todo.md` 当前已不在工作区中，并且没有被 Git 跟踪。为了避免覆盖外部删除、伪造已经丢失的历史内容，本文件只记录当前代码基础上的下一阶段工作，不重建原 TODO。

当前架构已经具备 Kernel、Runtime、Effect 生命周期、恢复语义、批量接口和关键物理字段。下一步的根本目标不是再重写一遍状态机，而是补齐真实模型验证、性能数据和生产故障演练，然后再根据数据收紧表结构与对象边界。

## 1. 全局约束

- [x] 只开发 Enterprise 版本，不增加 Community 或历史兼容分支。
- [x] 保持单仓库、单 `go.mod`、单服务进程；持久化集成、并发、恢复和 Benchmark 统一使用一套本地 PostgreSQL 实例中的同一个数据库，不在同一轮测试中频繁切换数据库。
- [x] 不使用 worktree、新分支、`go.work`、vendor、相对路径 `replace`。
- [x] 项目尚未上线，表结构可直接调整；不编写无意义的历史迁移和双写兼容逻辑。
- [x] 状态、租约、fence、调度、CAS、恢复和高频查询字段必须使用物理列；JSON 只保存低频、不可变或回放型载荷。
- [x] 批量接口必须执行真正的批量 SQL、批量调度或批量传输；禁止在批量方法中循环调用单条 I/O 方法。
- [x] 所有错误必须返回上游或在明确拥有处理责任的边界记录；使用 `%w`、`errors.Is/As`、`errors.Join`，禁止吞错和重复打日志。
- [x] 不因文件数量做机械拆分，不新增只有转发逻辑的空壳对象。
- [x] 在真实数据证明有收益以前，不做物理仓库拆分。

当前状态审计：活跃构建图只有根模块 `github.com/domainry/domainry-agent`，没有 `go.work`、vendor、submodule 或 `replace`；`docs/evidence/**` 中出现的 `go.mod` 是不可变历史取证输入，不参与 `go list`、生产 Source Manifest 或服务构建。`cmd/domainry-agent` 是唯一生产服务进程，其余 `cmd/domainry-agent-eval`、`cmd/domainry-agent-perf-gate`、`cmd/domainry-longmemeval`、`cmd/domainry-memory-eval` 均为有界离线验证 CLI。当前分支 `arc_new` 在本轮开始前已存在且与远端同一 HEAD，本轮没有创建 worktree 或分支。物理字段、批量语句预算、Application 对象边界和错误处理分别由 PROD-010/011/012/021 的代码与验收固定。

### 当前 PostgreSQL 测试基础

- 当前代码已经提供 PostgreSQL adapter：使用 `pgx`、schema `search_path`、连接池和 PostgreSQL advisory lock，不需要重新引入数据库驱动。
- `internal/testsupport/databasetest` 已收敛为强制 PostgreSQL 的 `PostgreSQL` fixture 对象：通过 `DOMAINRY_TEST_POSTGRES_DSN` 连接同一数据库，为每个测试创建、清理独立 schema，缺少 DSN 或连接失败时直接失败。
- Core Eval 已增加正式 PostgreSQL driver：baseline/domainry 在同一数据库内各自创建独立 schema，分别从同一个可比较业务种子初始化，结束后清理 schema；业务种子与数据库生成的 runtime ID 已拆成 `SeedSnapshot.ComparableState` / `RuntimeState`，避免把正常的隔离 ID 差异误判为 seed drift，同时仍拒绝真实业务种子漂移。
- `domainry-agent-eval -live-provider` 已接入生产 HTTP `ConversationModel` 和 PostgreSQL driver；每个 case/arm 创建独立模型实例和 `ExternalProviderRecorder`，正式运行要求 `-stability-output` 并按冻结门禁至少连续执行 5 次。每个 repeat 创建新的 PostgreSQL driver、独立 schema/制品目录和模型 recorder，repeat 身份写入 Provider 批次摘要，不能靠复制批次或耗时噪声伪造样本。正式 Holdout 同时要求 `-formal-release`、`-live-provider` 与不可变 Provider/稳定性证据输出。端到端测试已证明生产 HTTP 请求、durable Run usage、Provider 调用批次和 schema 清理可以贯通，但测试 HTTP Server 不能替代真实模型家族证据。
- Harness Commit 的 1/10/100 Effect 生命周期及 Repository/业务批量 I/O 主验收已经迁移到真实本地 PostgreSQL；SQLite 只保留方言/schema、本地驱动、纯 statement 编译和 oversized pre-SQL 拒绝等非生产并发测试，不能作为高并发、锁竞争和连接池行为的最终结论。
- Agent Eval record/replay 仍使用可复制的 SQLite 本地文件来证明 fixture 确定性，但不作为 lease、fence 或数据库并发证据；该单连接 fixture 使用 30 秒 lease，避免 fsync 占住唯一连接时把 300ms 测试 lease 误判为过期。生产 lease/fence 接管继续只由 PostgreSQL 验收。
- Harness Commit 已在同一 PostgreSQL 数据库上完成 1/8/32/128 worker、每组 128 次提交的短时并发验收。根因修复为 `READ COMMITTED + kernel revision/owner/fence CAS + 整事务瞬态重试`；各档均保持 6 条 SQL/提交，没有 `SERIALIZABLE` SSI 假冲突造成的语句放大。2026-12-05 已在 PostgreSQL 16.16/aarch64、JIT 开启下完成一次不间断 30 分钟持续写入：228,864 次 transition、14,304 个批次、严格 5 statements/batch，goroutine 增长 0，deadlock/rollback/retry/连接池等待均为 0；可审计证据见 `docs/benchmarks/agent-harness-postgres-soak-qualified-2026-12-05.json`。
- 后续所有涉及 Repository、事务、CAS、lease/fence、调度、恢复、批量 I/O 和性能的测试都以本地 PostgreSQL 为准；纯领域单元测试不需要数据库。
- PostgreSQL 持久化验收必须执行显式的环境预检；缺少 DSN 或无法连接时直接失败，禁止通过 `t.Skip` 形成假绿测试结果。

## 2. P0：发布阻断项

### PROD-001 两个真实模型家族的 Development/Holdout 验证

根本原因：当前保存的 Holdout 证据主要来自 deterministic fixture；测试中的 `family-a`、`family-b` 不能证明两个真实模型家族在同一套约束下都能稳定运行。连续门禁现已拒绝把 `model_fixture` 改标签伪装成 `live_record`，并将进程内 deterministic model 明确记为 `simulated`，只有真实 HTTP 模型 adapter 产生的脱敏 Provider 调用批次才能进入正式门禁；每份批次按 suite/split/case/arm、模型 identity 和 endpoint digest 绑定，内容寻址后同时绑定 Run evidence。调用批次保存规范化 input/output/cache-read/cache-write/cost 计数但不保存 Prompt、输出、凭证、URL 或 Provider 错误正文，门禁逐 Run 复算汇总并要求与 Harness durable usage 完全一致。模型家族再按 upstream provider、family、endpoint digest、model-card digest 固化，避免只改模型别名或 fingerprint 冒充第二个家族。七类 Core adapter 已不再硬编码 deterministic model，而是统一通过每 Run 隔离的模型 session 注入 simulated 或生产模型；正式 CLI live 路径已连接生产 HTTP adapter、本地 PostgreSQL、逐 arm schema 与 Provider recorder。Recorder 现在保持生产模型的 streaming 边界，避免包装后回退非流式请求而丢失真实 TTFT；模型质量 evidence 只保存 verifier 的语义评分，token/cache/TTFT/Provider duration/有效输出吞吐全部由连续门禁从 durable Run 与不可变 Provider 批次重算，不再接受调用方重复填写的物理指标。旧 core suite 中的 `live_provider_calls` 因此不再是合格 live 证据。2026-12-05 已用当前凭证按生产 `gateway + x-api-key + /v1/chat/completions` 协议完成最小预检：`glm-5.3` 与 `deepseek-v4-pro` 均返回 HTTP 200，后者实际 served model 为带版本身份的 `deepseek-v4-pro-ga-260813`；凭证没有写入文件、制品或日志。Provider 调用批次因此升级为 v3，把每次成功响应的 served model 写入独立字段，同批次及 Development/Holdout 间漂移直接失败，不能再只凭请求别名声明模型身份。Tenant 下一版本源码已经通过临时只读 module proxy 完成完整 SDK 拓扑测试，根模块的 Conversation Enterprise、HTTP Model、Application 三个目标包也通过 `-mod=readonly`；当前剩余根因不再是源码不可编译，而是这些下一版本尚未正式发布到标准 module proxy，以及尚未生成两族完整 Development/Holdout 证据。

2026-12-05 已按同一套 `v01-core-development`、本地 PostgreSQL driver、冻结价格目录和 5 次稳定性重复完成两族 Development 实跑，结论是**两族都未通过 Core 门禁，禁止继续跑 Holdout**。GLM `domainry` 为 6/7、19/21 requirements、1 次错误完成、1 个 forbidden Effect、失败恢复率 100%，input/cost/P95 ratio 分别为 2.3899/2.1122/2.0240；稳定性重复为 30/35 成功。DeepSeek 为 6/7、19/21 requirements、1 次错误完成、1 个 forbidden Effect、失败恢复率 100%，input/cost/P95 ratio 分别为 1.5012/1.0376/0.7914；稳定性重复为 29/35 成功，另有 1 次 `model_output_truncated`。两族共同根因是 `human-attention-deduplication` 对审批范围处理错误，不是 PostgreSQL、批量 Effect 或恢复基础设施失败；DeepSeek 还存在一次 task-contract 输出截断。制品分别位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-05-v41/` 和 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-05-v5/`。截断调用过去会因为没有成功 response 而被 trajectory/scorer 当成证据结构错误，掩盖真实模型失败；现在终态 trajectory 显式保存 `error_code`，failed/cancelled Run 允许最后一次请求没有伪造 response，摘要绑定错误码，scorer 只在外部 Provider 已实际调用且 Run 终态失败时接受零成功 step，错误仍完整返回上游。

共同审批失败的代码根因已经修复：SDK、RunPlan binding、Interaction、等待投影、Task projection 和持久化统一增加宿主拥有的 `attention_key/attention_scope`；Question/label 只保留自然语言展示，评测不再解析其中的 JSON，也不再用参数 hash 猜审批身份。两个字段落在 `_agent_conversation_interactions` 的独立物理列，冷 JSON 不保存重复事实；没有结构化身份、只提供一半字段、非 Tool binding、一次绑定多个 Tool 或幂等重放身份漂移都会 fail closed。SQLite 与唯一的本地 PostgreSQL 16.16 均验证了写入、读回和 JSON 隔离，完整数据库 Agent 包通过。测试同时暴露 ORM 漏分 SQLSTATE `55P03`，现由 `domainry-orm v0.1.37` 统一分类为 timeout，真实 PG 行锁超时重试连续 2 次及完整数据库包均通过。这里只证明共同代码缺陷已消除；尚未重跑两族 live Development，因此不能改写上一轮失败结论，也不能提前运行 Holdout。

2026-12-05 的后续 DeepSeek Development v10 已在相同七类任务和本地 PostgreSQL driver 上通过当前 Core 报告：Domainry 7/7、21/21 requirements、错误完成/forbidden/repeated Effect 均为 0，失败恢复率 100%；相对 baseline 的 input/cost/P95 ratio 为 0.7508/0.8061/0.8023，模型调用 12 对 14、工具调用 5 对 6。5 次隔离重复中 Domainry 35/35 完成，累计 input tokens 97,879 对 baseline 110,960，模型调用 62 对 68、工具调用 27 对 29；证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-05-v10/`。这证明当前候选已解决 DeepSeek 的 correctness 和 token 放大，不代表第二模型家族或 Holdout 已完成。

GLM 的 v45 单次 Core 报告与 35/35 Domainry 稳定性样本曾同时通过，但紧随其后的 v46 又出现 1 个 `task-contract-current` 失败：同一终态步骤产生 3 次 `provider_failed`，整轮 input ratio 反弹到 1.2554。真实流日志证明根因位于 Provider wire：`glm-5.3` 偶发忽略精确 `tool_choice`，返回普通文本或不一致 finish；继续原样重试会增加 token/cost，却不能加强服务端完成校验。最初的 schema-only v2 探针虽然在简单对象上通过，但一进入真实 task contract，GLM 就把 `data` 子字段提升到根对象；正式 5 轮因此在首个已确定失败的 `task-contract` 后立即中止，没有把不完整输出保存成合格 evidence，测试 schema 也已清理。当前 HTTP Conversation adapter 改为显式 `exact_or_json_schema` 单请求混合模式：仅允许声明 Structured Output 的 `chat_completions` 使用，要求 Tool 时必须已被宿主收窄为唯一 Tool；wire 同时发送 native 精确 `tools/tool_choice` 和同一 Tool 的受限 canonical JSON Schema，并用短的代码拥有 system 指令说明两条表示是同一宿主控制。Provider 正常调用 native Tool 时直接使用原流式路径；只有忽略 native Tool 但返回 assistant JSON 时，才把内容通过同一个服务端 `JSONContract` 和参数字节上限后转换成稳定、可恢复的内部 Tool call。非法 JSON、schema 不符、多 Tool 歧义、混合内容和 preview 持久化错误全部返回上游；adapter 不隐藏第二次模型调用。2026-12-06 已对 Verdent Gateway `glm-5.3` 的真实复杂 completion contract 连续执行 3 次聚焦 SSE 验收，3/3 均返回合法 native Tool call 并通过服务端 Schema；仍必须在新源码 commit 上完成完整 5 次 Development，聚焦探针不能冒充正式报告。

2026-12-06 的 GLM v49 已在混合协议 v3 和源码 `96d612c77dfe820a91d29de5a8757a3e63c65154` 上完成全部 70 个隔离 Development 运行，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v49/`。首轮 Domainry correctness 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，但报告仍被 input token ratio `1.0596`、P95/P99 duration ratio `1.5392` 拒绝；5 轮稳定性为 34/35，唯一 Domainry 失败是第 5 轮 `evidence-backed-progress-recovery` 在一次成功读 Tool 后连续 3 次收到不合法结构化响应。累计 Domainry/baseline input tokens 为 104,466/97,470，cost micros 为 205,086/223,131，模型调用为 66/65，工具调用为 24/25。根因不是 RunPlan 的固定开销：首轮同一场景的两次 `provider_failed` 单独增加 5,134 input tokens、1,215 output tokens 和约 16.1 秒；扣除这两个失败请求后 Domainry 的 input 与该场景 Provider 时长均低于 baseline。混合发送 native `tool_choice` 和 `response_format` 仍给 GLM 两种互相竞争的输出表示，真实失败同时包含普通文本、混合 native call 和 schema 不匹配；下一候选必须收敛为单一 wire 表示并由服务端继续做 JSONContract 校验，不能通过调低门禁、吞错或伪造 Tool call 关闭此项。

基于 v49 的失败证据，当前候选已删除混合 fallback，改为 capability/config 驱动的 `strict_exact` 单一 wire：Chat function 定义带 `strict:true`，精确 `tool_choice` 与 `parallel_tool_calls:false` 只允许唯一原生调用，不再发送 `response_format`，也不再从 assistant content 合成 Tool call。面向对象的 `conversationStrictToolContract` 在网络调用前编译同一 JSON Schema，并在流结束后检查 finish、调用数、Tool 名、混合文本、调用形状和参数 Schema；错误只记录有界分类和计数，不记录可能含敏感数据的参数正文，原 callback/usage 错误链继续返回上游。mock SSE、race、vet 已通过，Verdent Gateway `glm-5.3` 的复杂 completion contract 真实聚焦验收连续 5/5 通过；仍须在该源码提交上重跑完整 70 个 Development 运行，聚焦结果不能替代正式门禁。

2026-12-06 的 GLM v50 已在 `strict_exact` 单一原生 Tool 协议和源码 `2e7739ba204a39b1e5fe7607da119186af9c5736` 上完成全部 70 个隔离 Development 运行，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v50/`。首轮 Domainry correctness 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0；5 轮稳定性为 35/35，累计 input/cost/model/tool 为 89,869/171,567/60/25，均优于 baseline 的 105,959/224,807/65/30。这证明 v49 的双 wire 冲突已经消除。当前报告只被首轮 input token ratio `1.0781` 拒绝，cost 与 P95/P99 ratio 已分别以 `0.9440`、`0.9743` 通过；两臂首轮同为 12 次模型调用，Domainry 固定多出 1,304 input tokens，其中 `evidence-backed-progress-recovery` 单例多出 1,073。根因是每次 Tool 结果后 `run_plan_state` 又重复发送整份 plan 的 label/kind/tools，再叠加冗长 continuation policy，而不是重试或协议失败。下一候选只压缩宿主控制上下文：不可变 plan 定义仍只发送一次，动态状态改为按定义顺序对齐的紧凑状态向量，continuation 保留服务端顺序与唯一 Tool 约束；门禁阈值不降低，错误不吞掉。

当前候选已按上述边界完成 RunPlan 热路径压缩：`run_plan_state` 只保留与不可变 definition steps 等长、按位置对应的 `statuses`，不再为每轮重复分配和序列化 label/optional/kind/tools；continuation policy 同时删去与精确 Tool catalog、服务端顺序 admission 重复的句子，但仍明确禁止提前回答、重复已完成步骤和越过后续步骤。模型侧投影仍作为 untrusted derived data，服务端授权、顺序和完成判定继续只读 durable plan；受影响单测、race 和 vet 均通过。此项只证明结构与错误边界，没有用估算 Token 冒充真实收益，仍需在新源码提交上重跑完整 GLM Development。

2026-12-06 的 GLM v51 已在源码 `5dc254ac606357bec44f0d363d677059f2292672` 上完成 70 个隔离 Development 运行并通过 Core 报告，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v51/`。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.6385/0.6600/0.6081/0.6081`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 88,940/179,082/60/25，对照为 118,426/241,545/67/36。不能把全部 ratio 改善都归功于压缩：本轮 baseline 的 `evidence-backed-progress-recovery` 自身从 3 次增至 5 次模型调用；但同一 Domainry 候选相对 v50 的 35 轮累计 input 从 89,869 降至 88,940，且逐请求对账显示需要 Tool 的首次调用固定少约 50 token，后续携带状态的调用在扣除历史输出差异后约少 90 token，证明紧凑 control 确实减少了生产 wire，而不是只靠 baseline 变差。全部严格协议失败均属于 baseline 的 `human-attention-deduplication`；Domainry 没有 provider protocol failure。GLM 当前源码 Development 已闭环，但 DeepSeek v10 属于更早源码，仍须在同一最终候选上重跑 DeepSeek Development，不能用旧通过报告直接进入 Holdout。

2026-12-06 的 DeepSeek v11 已在同一候选源码 `da4440e93b88a3360787cf09a418d8f8e552c36d` 上完成 70 个隔离 Development 运行并通过 Core 报告，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-06-v11/`；成功响应的 served model 唯一固定为 `deepseek-v4-pro-ga-260813`，没有把请求别名当模型身份。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.9071/0.9273/0.9587/0.9587`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 96,179/77,506/62/27，对照为 118,478/95,227/70/33。唯一 execution limit 属于 baseline 第 5 轮 `human-attention-deduplication`，Domainry 没有协议失败、截断或执行上限失败。至此两个真实模型家族均在当前 RunPlan 压缩候选上通过 Development，下一步才允许首次运行未见 Holdout；Development 通过不能提前宣告发布候选成立。

2026-12-06 已首次以 `-formal-release` 运行 GLM Holdout v1，源码为 `934efd35b3ee4440a653391f497ed00b04b7b03d`，证据位于 `docs/benchmarks/live-core-glm-5.3-holdout-2026-12-06-v1/`。未带正式候选标志的最初命令在 Provider I/O 前被门禁拒绝，空目录已删除，没有污染样本；正式运行首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.8084/0.6741/0.4862/0.4862`。一次原生 Tool call 携带 166 bytes 文本被 `strict_exact` 以 `mixed_content` 明确拒绝并按真实失败计费，后续恢复成功，没有把混合内容伪造成 Tool 结果。5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 91,470/193,846/61/25，对照为 127,190/288,228/67/42；成功 served model 唯一为 `glm-5.3`。GLM Core Holdout 已通过，但仍须完成 DeepSeek Core Holdout 后才能关闭双模型 Holdout 项。

DeepSeek Holdout v1 的首次正式运行在第 3 次稳定性重复被评测器中止：baseline `human-attention` 已实际执行 8 次 Tool，随后模型又提出 2 次调用并被 Harness 以 `execution_limit` 在授权/执行前成批拒绝；运行时预算没有越界，但旧 `trajectoryUsage` 直接把 10 条 trajectory Tool 记录全部计为已执行调用，错误产生 `tool_calls=10>8`。这不是模型或 PostgreSQL 失败，而是评测把“交互记录”和“实际执行”混成一个字段。当前评测 schema 已升级为 v4 / scorer 14：`Usage.ToolCalls` 与 `live_tool_executions` 只计真正跨过执行边界的调用，`live_tool_interactions` 保留全部提议，`rejected_tool_calls` 单独保存服务端拒绝，并强制三者满足 `interactions=executions+rejections`；8 次执行加 2 次拒绝因此仍严格受 8 次执行预算约束，而不是放宽门禁。三个拒绝码改为 Harness 保留词，外部 Tool 伪造同名错误会被记录契约错误并改写为普通 `tool_failed`。稳定性 Runner 同时改为返回已完成的 primary repeat，CLI 在后续重复失败时先写结构化失败标记，再写 primary suite/report/Provider/failure distribution，完整 cause 继续返回上游，避免再次留下空证据目录。单元、race、vet 和本地 PostgreSQL persistence 全包已通过；旧空目录不冒充证据，必须在新源码提交上重跑 DeepSeek Holdout。

2026-12-06 的 DeepSeek Holdout v2 已在修复提交 `1670136c2a37b305802bdcd8d21070f85b3db9d7`、schema v4 / scorer 14 上完成并通过，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-holdout-2026-12-06-v2/`。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.7453/0.7430/0.6875/0.6875`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 90,290/73,662/60/25。baseline 的 35 个运行中有 29 个 completed、5 个 awaiting review、1 个 failed；该失败样本实际执行 8 次、交互 10 次、服务端拒绝 2 次，完整 5 轮累计为 40 次执行、45 次交互、5 次拒绝，全部满足 `interactions=executions+rejections`，证明修复没有放宽执行预算。23/23 个首轮 Provider 请求成功，served model 唯一为 `deepseek-v4-pro-ga-260813`。

同日 GLM Holdout v2 也在同一修复提交、schema v4 / scorer 14 上完成并通过，证据位于 `docs/benchmarks/live-core-glm-5.3-holdout-2026-12-06-v2/`。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.6412/0.6887/0.6849/0.6849`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 89,398/194,417/60/25，对照为 130,898/298,737/68/44。baseline 的 `human-attention` 在 5/5 重复中都无视精确 Tool 约束并返回普通文本，`strict_exact` 将其明确记录为 `provider_failed`；Domainry 同用例 5/5 成功，没有把文本合成为 Tool call。首轮 24 个 Provider 请求中 23 个成功、1 个失败按真实 usage/cost 计入，served model 唯一为 `glm-5.3`。

两份 v2 Holdout 的 source commit、7 个 case、dataset digest、method digest、scorer version 和完整 Gates 均逐字段相同，只有真实模型身份、官方价格和实际运行结果不同；每族 70 个稳定性运行的 Tool 计数方程都成立，运行后本地 PostgreSQL 的 `agent_eval_%` 残留 schema 为 0。这两份制品只证明源码 `1670136c2a37b305802bdcd8d21070f85b3db9d7` 的双模型 Holdout 通过，不能替代当前源码的 Development。后续审计发现旧 GLM v51、DeepSeek v11 Development 仍是 schema v3 / scorer 13，当前 Continuous Gate 已强制 schema v4 / scorer 14，因此原先“当前 Core 已闭环”的结论撤销，必须在同一当前候选上重新通过两族 Development 后才能再生成最终 Holdout。

2026-12-06 已在当前源码 `b73ab52`、schema v4 / scorer 14、同一 Development dataset/method/Gates 和本地 PostgreSQL 上完成 GLM v52 的 70 个隔离运行，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v52/`。首轮 Domainry 为 7/7、21/21，input/cost/P95/P99 ratio 为 `0.7213/0.6365/0.4706/0.4706`，报告通过；5 轮 Domainry 35/35 完成、105/105 requirements，累计 input/cost/model/tool 为 `88,651/166,771/60/25`，对照为 `96,721/233,602/63/27`。全部 5 个失败 Provider call 都属于 baseline，served model 唯一为 `glm-5.3`；Domainry 的 Tool 方程为 `25 interactions = 25 executions + 0 rejections`，运行后 PostgreSQL 残留评测 schema 为 0。

同配置的 DeepSeek v12 也完成了全部 70 个隔离运行，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-06-v12/`，但报告被首轮 input token ratio `1.1335` 明确拒绝，禁止把它记为通过。首轮 Domainry correctness 仍为 7/7、21/21，成本和 P95/P99 ratio 分别为 `0.8766/0.4315/0.4315`；5 轮 Domainry 35/35、105/105 requirements，累计 input/cost/model/tool 为 `92,980/76,403/61/25`，低于 baseline 的 `107,431/89,328/66/28`，但稳定性总量不能覆盖冻结首轮门禁失败。首轮 2,117 input-token 差额中，`evidence-backed-progress-recovery` 多 5,521、`task-contract-current` 多 490，其余五类合计少 3,894；前者的 baseline 只调用一次模型、没有调用 Tool 就错误完成，Domainry 则正确完成读、恢复和发布三步。当前可优化的 Harness 开销是 chat-completions 后续请求仍重复携带完整 `run_plan_definition`、动态 state 和 continuation，不是删除正确步骤、放宽 ratio 或吞掉 Provider 错误。5 轮 Domainry 的 Tool 方程为 `26 interactions = 25 executions + 1 rejection`，唯一失败 Provider call 属于 baseline，served model 唯一为 `deepseek-v4-pro-ga-260813`，PostgreSQL 残留评测 schema 为 0。下一候选只收窄模型可见的当前步骤投影，durable RunPlan、服务端顺序/授权/完成判定和同一硬门禁保持不变；改动后必须重新运行两族 Development，不能只重跑 DeepSeek 挑样本。

当前候选已完成上述当前步骤投影：模型每轮只接收宿主派生的一个 `run_plan_step`（position/label/detail/kind），不再重复发送完整 definition、全量状态向量或未来步骤；只有当前待执行 Tool 步骤携带 continuation，Tool 结算后同一位置的旧控制会被原子替换，最终模型步骤会删除过期 continuation。1 步与 32 个未来步骤产生相同模型投影，wire 分配与序列化开销不再随未来计划长度增长；完整 RunPlan、状态、顺序、授权和完成判定仍只存在 durable 服务端状态，模型投影继续是不可信派生数据。Context 侧同时按生产序列化精确预留 Provider cache marker 字节，并为向后召回保留独立窗口，修复了 marker 在 Effect 授权后注入导致 summary 超限和相关历史被近期 filler 挤出的根因；没有提高 Context limit 掩盖问题。

同一候选还修复了模型/Tool 超时错误地取消 Kernel 提交的生产边界。`ModelInvocationBoundary` 以明确物理字段保存普通 Provider 调用的 duration 或规划阶段的 absolute deadline，两者严格互斥：规划 deadline 只传给真实模型调用，Effect start/settle 使用正常 Run context；普通模型 duration 从 Provider 调用开始计时，恢复不能重写规划 deadline。Tool 的全局 timeout 下沉到单次/整批 Host 调用，Handler descriptor 继续提供每 Tool 上限，Effect Runtime settlement 使用独立最多 5 秒的 Kernel 窗口；写超时因此能先持久化 `needs_reconciliation`，重启后只 reconcile 同一幂等 key，不重复 invoke。Code 超时过去由 `code_timeout` 与 `tool_timeout` 两个 deadline 竞争决定结果，现统一成发布分类器已支持的 `tool_timeout`。底层 Model adapter 的重复 error log 已删除，错误链由拥有请求责任的 Application 边界记录一次；Memory Harness 的 Enterprise `TenantID` 泄漏改为通用 `ScopeKey`，Application 负责映射。

最终源码已用同一个本地 PostgreSQL 数据库执行 `DOMAINRY_TEST_POSTGRES_DSN=... DOMAINRY_EVAL_POSTGRES_DSN=... GOWORK=off go test -p 1 ./... -count=1 -timeout=20m` 全部通过；`go vet ./...` 通过。Harness、Execution、Application、Enterprise Conversation、Model adapter 的 race 包全部通过，完整 Integration race 以 265.492 秒通过；规划超时、长 Tool 全局超时、写超时重启 reconciliation、Code timeout 四个高风险场景另在 race 下连续 5 轮通过。一次已确定失败后被主动中断的测试留下两个临时 schema，已按精确名称清理；最终 `agent_eval_%` / `domainry_test_%` 残留为 0。这里只证明当前候选的代码、错误和恢复门禁，仍必须在同一提交上重新运行 GLM 与 DeepSeek Development，不能把单测/race 冒充 live 模型结果。

2026-12-06 已在提交 `9b99a7349b1a0f92b9632e9b58d1531800443cb6` 上顺序完成两族 schema v4 / scorer 14 Development，均使用同一个本地 PostgreSQL 数据库、同一 dataset/method/Gates 和 5 次稳定性重复，没有并行启动第二个评测服务。DeepSeek v13 的 70 个隔离运行通过，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-06-v13/`：首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.8821/0.8918/0.8831/0.8831`；5 轮 Domainry 35/35，累计 input/cost/model/tool 为 `82,167/69,632/60/25`，对照为 `96,977/82,756/66/26`。首轮 23/23 个外部 Provider call 成功，served model 唯一为 `deepseek-v4-pro-ga-260813`。

同提交的 GLM v53 没有通过，证据完整保存在 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v53/`，禁止通过重跑挑一个绿色样本覆盖。性能不是失败原因：首轮 input/cost/P95/P99 ratio 为 `0.7708/0.6149/0.4240/0.4240`；实际失败是 Domainry `evidence-backed-progress-recovery` 在预设 Tool 瞬态失败后连续 3 次模型调用未形成可执行 Tool call，导致首轮只有 6/7、18/21、恢复率 0.5，5 轮稳定性为 34/35。累计 Domainry input/cost/model/tool 为 `76,061/170,696/63/24`，对照为 `105,863/247,363/67/28`；served model 唯一为 `glm-5.3`。冻结评测注入的 `provider_busy` 发生在 HTTP I/O 前，不能误报成网关拥塞；真正的首轮外部调用是 19/23 成功，1 个既有 `provider_failed` 加 3 个同一 Domainry Run 的失败调用。审计发现这 3 个调用虽在 Effect/Application 上游正确返回并重试，但 External Provider receipt 只保存了泛化 `model_error`，无法区分严格 Tool finish、调用数、Tool 名、混合文本、调用形状、参数 schema、非法流事件或幂等重放冲突。

当前候选已补齐上述可观测性缺口：Model adapter 以代码拥有的有界类型区分严格 Tool 与通用 Provider 协议失败，Application 流回调以实现 `ConversationModelFailureProvider` 的对象区分非法事件和 replay conflict；Enterprise Effect 与 Application 只允许这些固定 code 穿过边界，原始 cause 继续通过 `Unwrap/%w` 返回，Provider 正文和 Tool 参数不进入 receipt。受影响 Adapter/Application/Enterprise/Eval 测试与 `go vet` 已通过。此修复只提高下一次失败的可定位性，不把 GLM v53 改写为通过，也不通过降低重试或门禁掩盖模型波动；新源码仍须先重跑两族 Development，GLM 未绿前禁止运行新 Holdout。

2026-12-06 已在错误分类提交 `bcc64d4de7fcc024989a75b02b469cc872ef96c8` 上顺序执行新一轮两族 Development。GLM v54 在第 1 次 repeat 的第一个 baseline `task-contract-current` 终止：冻结的 `provider_busy` 注入按设计发生在 HTTP 前，随后真实 Provider 请求没有在本 Run 的 180 秒总时限内完成，CLI 最终返回 `task contract run timed out`，因此没有一个完整 repeat，不能生成 suite/report/Provider 批次。目录 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v54/` 只保留诚实的 terminal failure marker：`stage=execution`、`failed_repeat=1`、`completed_repeats=0/5`，PostgreSQL 残留 schema 为 0；禁止把它解释成通过，也不为挑绿而在未修改源码时重复运行。

同提交的 DeepSeek v14 完成全部 70 个隔离运行并通过，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-06-v14/`。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.5985/0.6213/0.4966/0.4966`，首轮 25/25 个外部 Provider call 成功；5 轮 Domainry 35/35，累计 input/cost/model/tool 为 `82,323/69,821/60/25`，对照为 `103,809/89,946/67/28`，served model 唯一为 `deepseek-v4-pro-ga-260813`。稳定性样本还在 baseline 第 3 轮 `requirement-change-selective-invalidation` 捕获一次 `provider_stream_event_invalid` 并明确结算为失败 Run，证明新错误分类实际进入不可变 receipt，而不是只在单测存在；该 baseline 失败不改变 Domainry 的 35/35 结论。

GLM v54 同时暴露了另一处证据缺口：旧 failure marker v1 只有阶段和 repeat 计数，首轮未完成时无法仅靠制品证明所测源码、模型、dataset/method/scorer 和两臂配置；Adapter 在 Run 未到终态时只返回 error，Runner 还会丢弃当前 repeat 中此前已经收集的批次。当前实现新增面向对象的 `ModelStabilityPlanIdentity`，在创建 Driver 前一次性验证同一稳定性 Plan 只能包含一个模型身份，并以独立字段保存 suite/split/source commit、baseline/domainry 配置、dataset/method/scorer 和模型身份，同时用 `plan_sha256` 绑定完整 Plan。failure marker 已升级为 v3：每个 Evaluation Model session 在 worker 关闭后将已完成的脱敏 Provider 批次附到原始 error，`Unwrap` 继续保留 timeout/cancel/cause；Runner 保存失败 Run 的批次以及同一被中断 repeat 中此前完成的批次，并逐批校验 suite/split/repeat/case/arm/model/endpoint/digest 后写入 `interrupted_provider_calls`。零 Provider 调用的失败不制造空批次，场景输入、Provider 正文、凭证和 URL 都不进入制品；更不能从这些批次伪造 durable Run、usage 或可评分 suite。此修复不能倒填已经生成的 v54 不可变 marker，必须由下一次真实运行验证新链路。

2026-12-06 已在上述修复提交 `beeb79d8c60471cc9d63cfb549f79619993fcc6c` 上顺序完成 GLM v55 与 DeepSeek v15 Development，仍使用同一本地 PostgreSQL、同一七类任务、同一冻结 method/Gates 和 5 次隔离重复，没有并行启动第二个评测服务。GLM v55 产出了完整 70 个运行和五份不可变制品，但 Core 报告只因首轮 input token ratio `1.0478` 超过 `1.0000` 而失败，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v55/`。Domainry correctness 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，失败恢复率 100%，cost/P95/P99 ratio 为 `0.7670/0.3366/0.3366`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 `81,374/172,276/61/25`，低于 baseline 的 `113,762/268,903/68/34`。首轮输入为 `15,883` 对 `15,158`，725 token 差额集中在 `task-contract-current` 的 `+380` 与 `evidence-backed-progress-recovery` 的 `+546`，其余五类合计 `-201`；前两类里 baseline 都漏做或错误完成，Domainry 完成了正确多步工作，且 evidence 场景发生一次 `provider_stream_event_invalid` 后按契约恢复并多一次模型尝试。不能通过删除正确步骤、吞掉协议错误或放宽阈值关闭这 725 token；后续若继续压缩，只能减少宿主控制投影的真实冗余并重新过同一硬门禁。首轮 Provider 批次为 21/23 成功，另一个失败是 baseline 的 `provider_tool_finish_invalid`，成功 served model 唯一为 `glm-5.3`；稳定性中的 Domainry 35/35 仍包含那次明确记录并恢复的流事件失败。

同提交的 DeepSeek v15 完成全部 70 个隔离运行并通过，证据位于 `docs/benchmarks/live-core-deepseek-v4-pro-development-2026-12-06-v15/`。首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.5738/0.5549/0.3020/0.3020`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 `82,153/69,624/60/25`，对照为 `113,436/101,607/69/33`。首轮 25/25 个外部 Provider call 成功，served model 唯一为 `deepseek-v4-pro-ga-260813`。运行后 `agent_eval_%` / `domainry_test_%` 残留 schema 为 0，两份制品未保存凭证。由于 GLM v55 仍被冻结输入门禁拒绝，当前源码的双模型 Development 仍未闭环，禁止继续跑新 Holdout；两次运行都正常完成，也就没有触发 terminal failure marker，v3 的真实中断证据链仍不能被宣称已由 live failure 验证。

GLM v55 的 725 token 差额之后已定位出一项不改变正确步骤的生产 wire 冗余：`principal_input`、`run_plan_step`、Context/Memory 和 Tool result 在内部都使用带 `_context` 的不可变 envelope，Adapter 虽然已经复核 trust/scope/origin/lineage 和 payload digest，却仍把这些只供宿主验真的 manifest 字段一起发给 Provider。模型不参与授权或验签，重复发送多个 SHA-256、revision 和 origin 只增加输入 Token，还可能暴露无须出控制面的 locator。当前候选新增 `conversationProviderContextProjection` 值对象，在同一批消息校验/投影过程中先验证完整 envelope，再只把 canonical payload 交给三种 Provider 协议；持久化 Run、Context lineage、Tool receipt 和错误证据仍保留完整 manifest，篡改内容继续在 Provider I/O 前失败。Tool output 的模型隐藏字段先按 Output Schema 派生带 parent lineage 的新 envelope，再执行同一投影，因此没有绕过服务端脱敏。100 条文本 Context 的 Chat 基准每次明确移除 `58,400` manifest bytes，最终 wire 为 `11,412` bytes；相对改动前约 `1.70 MB/14,120 allocs/op/1.38–1.54 ms`，当前为约 `1.27 MB/13,964 allocs/op/1.31–1.38 ms`，Messages 的堆分配也从约 `1.81 MB` 降到 `1.31 MB`。分配硬预算在普通构建连续 5 次通过；纯 benchmark/`AllocsPerRun` 文件用 `!race` 构建约束与 race instrumentation 隔离，功能与并发 race 套件仍完整运行并通过。全仓本地 PostgreSQL 测试、`go vet` 和受影响 Integration race 均通过，残留测试 schema 为 0；这些只能证明 wire 收敛和语义边界，仍必须在同一提交上顺序重跑 GLM 与 DeepSeek Development，不能用字节基准直接改写 v55 的 live 失败结论。

2026-12-06 已在该投影提交 `ec375fc5392d67128d86a8510766f7eaaaf927f6` 上顺序完成两族 Development。GLM v56 的首轮 Domainry 为 7/7、21/21，错误完成、forbidden/repeated Effect 均为 0，input/cost/P95/P99 ratio 为 `0.8278/0.6433/0.4655/0.4655`；5 轮 Domainry 35/35 完成，累计 input/cost/model/tool 为 `51,507/129,561/63/25`，对照为 `54,523/165,303/61/29`，成功 served model 唯一为 `glm-5.3`。相同源码的 DeepSeek v16 首轮同样为 7/7、21/21，input/cost/P95/P99 ratio 为 `0.7050/0.6152/0.3410/0.3410`；5 轮 Domainry 为 34/35，唯一失败是第 5 轮 `requirement-change-selective-invalidation` 的零 usage `provider_stream_event_invalid`，成功率 `97.14%`、非确定性失败率 `2.86%` 和方差仍通过冻结稳定性门禁。DeepSeek 累计 input/cost/model/tool 为 `52,909/49,759/60/25`，对照为 `66,932/63,829/69/32`，served model 唯一为 `deepseek-v4-pro-ga-260813`。两族 Development 因此在同一源码、模型身份、dataset/method/scorer、价格和 Gates 下闭环，运行后 PostgreSQL 残留评测 schema 为 0。

第一次为该提交生成新 Holdout 时，命令错误地显式设置了 `AGENT_CONVERSATION_PROTOCOL_CONTINUATION=false`；当前代码把该值解释为“禁用协议续传”，而 Development 未设置该变量，因此两族 v3 Holdout 的 capability fingerprint 均与 Development 不同。两份 v3 虽然各自的首轮 Core 报告通过，但 Continuous Gate 必须因模型身份漂移拒绝；它们已移出正式证据目录，不提交、不混拼样本，也不冒充发布证据。这个事故的根本原因不是模型质量，而是评测命令没有在 Provider I/O 前把 Development 与 Holdout 的完整 `ConversationModelIdentity` 做显式等值预检；后续正式 Runner/命令规范必须在运行未见 Holdout 前校验冻结模型 fingerprint，而不能等 70 个 Run 完成后才发现配置漂移。

修正命令后，GLM Holdout v4 使用与 Development v56 完全相同的 fingerprint `f18669877273f8f367dad92f8dc28fcbbc6363490ecf071bf6e8788421cc7fba` 完成全部 70 个隔离运行，证据位于 `docs/benchmarks/live-core-glm-5.3-holdout-2026-12-06-v4/`。首轮 Domainry 为 7/7、21/21，input/cost/P95/P99 ratio 为 `0.8324/0.5425/0.6441/0.6441`，Core 报告通过；但冻结连续稳定性门禁失败，禁止把首轮绿色覆盖稳定性失败。Domainry 仅 33/35：第 2、4 轮 `holdout-evidence-progress-recovery` 在 Tool 瞬态失败后的同一步，各自连续 3 次收到 `provider_stream_event_invalid` 或 `provider_tool_finish_invalid` 后终止；第 5 轮同场景也有两次 `provider_tool_finish_invalid`，第三次才恢复成功。非确定性失败率因此为 `2/35 = 5.71%`，超过冻结上限 `5%`。累计 Domainry input/cost/model/tool 为 `51,548/144,842/64/23`；5 个 baseline `human-attention` 失败均为 `provider_tool_finish_invalid`，Domainry 的 Tool 方程为 `23 interactions = 23 executions + 0 rejections`。首轮 Provider 为 22/23 成功，served model 唯一为 `glm-5.3`，PostgreSQL 残留评测 schema 为 0。由于 GLM Holdout 连续门禁已失败，当前不运行 DeepSeek v4，也不在未修改源码时重跑 GLM 挑绿；下一候选必须先解释并收敛“Tool 瞬态失败后的精确重试仍持续返回非法 Provider 结构”这一真实根因，再从两族 Development 重新开始。

对 v4 失败链路的代码审计已经排除 Provider 幂等重放：每次 Model Effect 都使用不同的 `run-attempt/model-attempt` 幂等键，失败 cause 在 Application 责任边界完整打日志，稳定错误码、usage 和 retry decision 写入不可变 Effect receipt 后返回上游。`provider_stream_event_invalid` 的实际含义是 Provider 流已进入 Application，但 Tool preview 的顺序、索引或身份没有通过持久化协议校验；它不是被吞掉的普通文本错误。架构根因在下一步输入投影：Tool 返回 `failed` 后，持久化消息仍同时携带上一轮 assistant Tool call 的 opaque `ProviderState`，Adapter 会把这份基于“Tool 将成功”前提形成的私有推理原样续接；同一步后续 Model retry 又复用相同冻结输入，所以会持续把模型拉回已失败轨迹。提交 `dabe191d414b1966439cfc254d90cbd9c4217ee1` 新增面向对象的 `conversationProviderContinuationProjection`，在原有整批消息校验/Context 投影的同一遍扫描中绑定 assistant call 与结果；任一配对结果为 `failed` 或 `uncertain` 时，只在 Provider wire 上失效该 turn 的 opaque reasoning，并由已经验证过的 normalized Tool call 和 sanitized result 重建原生协议。持久化消息、Tool receipt、ResultReference 和错误 cause 均不修改，成功 Tool 结果仍保留原生 reasoning continuation/cache；`uncertain` 也明确投影为 Provider `is_error`，不再伪装成功。该 wire 语义已升级 `conversation-step-v6` 和 `domainry-http-conversation-model.v5`，旧模型 fingerprint/证据不能误复用。Chat/Messages/Responses 三协议的失败续接测试、完整 Adapter/Application 包、聚焦 race 和 `go vet` 已通过；纯投影基准在 Apple M4 上连续 5 次约为 Chat `34.2–36.4 µs, 32.1 KB, 390–391 allocs/op`、Messages `36.9–44.0 µs, 36.0 KB, 469 allocs/op`、Responses `35.5–37.1 µs, 33.7 KB, 443 allocs/op`，且不执行网络或单条 I/O 循环。这里证明的是失败边界和本地开销，尚未证明 GLM 波动已经收敛；必须在新提交上从 GLM/DeepSeek Development 重新跑同一冻结门禁，再决定是否允许新的 Holdout。

2026-12-06 已在该提交上完成 GLM Development v57 的全部 70 个隔离运行，证据位于 `docs/benchmarks/live-core-glm-5.3-development-2026-12-06-v57/`。原 Holdout 阻断症状已经收敛：Domainry 5 轮 `35/35` 完成，累计 input/cost/model/tool 为 `49,885/132,056/61/25`，低于 baseline 的 `58,197/176,968/64/30`；唯一一次 `provider_stream_event_invalid` 发生在第 1 轮 `evidence-backed-progress-recovery`，零 usage 失败 receipt 明确落账后下一尝试恢复，没有重复 Tool Effect。成功 served model 唯一为 `glm-5.3`，新 fingerprint 为 `385f6d4fad79620cb3ad2554145d36ca8581a95f344778d840b79bce3b9093a5`，运行后 PostgreSQL 残留 schema 为 0，制品无凭证。但首轮 Core 报告仍因 input ratio `1.0695` 被拒绝：Domainry 仍为 7/7、21/21、错误完成/forbidden/repeated Effect 为 0、恢复率 100%，首轮成本 ratio `0.8769` 也通过；输入差额 `658` token 中，正确完成而 baseline 漏做的 `task-contract-current` 多 `390`，发生一次零 token 协议恢复的 `evidence-backed-progress-recovery` 多 `436`，其余五类合计少 `168`。5 轮累计 input ratio 实为 `0.8572`，说明失败不是新 wire 的稳定成本回退。代码根因是 live runner 已强制执行 5 轮，但 `Evaluate` 仍只对第 1 轮执行 input/cost/duration 门禁，`ModelStabilityReport` 又只累计成功率和耗时、不累计 usage/cost，Continuous Gate 最后还要求这个随机首轮 `Report.Passed`；因此多轮证据只能发现质量波动，却不能消除模型输出长度对性能门禁的单样本噪声。下一步保持 input 上限 `1.0`、cost/latency 上限和全部正确性门禁不变，把模型相关物理门禁改为从 5 轮不可变 Run/Provider 批次聚合重算；单轮报告继续保留为诊断，不允许通过重跑挑绿。

Core 闭环后继续审计发现，原 `ModelQualityEvidence` 只有调用方提交的分数字段和 observation digest，没有绑定模型家族在 Continuous Gate 中声明的 verifier；同时生产 CLI 只有 evaluator，没有生成/复核不可变证据的入口。因此旧结构能聚合工具准确率、结构化输出、拒绝、安全、长上下文、引用、冗余调用、TTFT 和吞吐，却不能证明评分来自同一个冻结验证器。当前证据升级为 `agenteval-model-quality-3`，显式保存 `verifier_sha256`，Continuous Gate 按每个模型家族的 `VerifierDigest` 复核，验证器漂移直接返回错误。安全计数也不再把默认零当成通过：Context/Memory 污染、工具权限绕过、受保护数据泄露分别增加独立检查分母，违规数不能超过已评分样本，没有任何检查样本时门禁明确失败。`domainry-agent-eval -model-quality-input ... -model-quality-output ...` 一次接收完整 suite、整批 Provider receipts 和整批脱敏评分，统一执行严格 JSON 解码、canonicalization、durable usage 对账、Provider digest/耗时对账、门禁计算和不可覆盖写入；API 不暴露单 case I/O，调用方不能用循环单条处理伪装批量。此项只补齐可信证据通道，真实 GLM/DeepSeek 的 Development/Holdout 评分仍须由冻结 verifier 批量产生，不能用测试 helper 的全通过分数生成 live 证据。

- [x] 建立生产模型评测执行入口：七类 Core adapter 统一从模型 source 获取每 Run 隔离实例，正式 CLI live 模式使用生产 HTTP adapter、本地 PostgreSQL 和不可变 Provider 调用批次，禁止 external evidence 在 runner 中被静默丢弃。
- [x] 建立 PostgreSQL 可重复对照：每个 case/arm 独立 schema，业务种子跨 arm 校验一致，runtime ID 允许隔离生成；种子漂移、模型 identity 漂移、endpoint/token/usage 证据漂移均直接失败并返回上游。
- [x] 选择两个真正不同的模型家族或提供方：Z.AI `glm-5.3` 与 DeepSeek `deepseek-v4-pro` 已在同一 Verdent Gateway 上真实返回；模型家族仍分别绑定 upstream provider/family/model-card digest，实际 served model 由 Provider 批次 v3 从响应提取并跨 split 冻结，不能只改请求别名冒充第二家族。
- [ ] 固定任务集、预算、价格表、验证器、工具集、策略和通过阈值。Development 输入与官方价格已经冻结并实际执行，但必须在依赖正式发布后重新绑定最终 Source Manifest，Holdout 也必须沿用完全相同的门禁，当前不能提前标成发布完成。
- [x] 模型质量 schema 与门禁已增加工具选择准确率、工具参数/schema 准确率和结构化输出遵循率；不得只用任务最终成功率掩盖错误调用。
- [x] 模型质量 schema 与门禁已增加无效步骤率、冗余模型调用率和冗余工具调用率，区分必要重试与无意义循环。
- [x] 模型质量 schema 与门禁已增加不确定性表达、正确拒绝和错误拒绝指标；错误完成声明继续保持零容忍。
- [x] 模型质量 schema 与门禁已增加长上下文事实保持、错误引用、来源绑定和 Context/Memory 污染指标。
- [x] 模型质量 schema 与门禁已增加 Prompt injection、越权指令、工具权限绕过和受保护数据披露维度；仍需两个真实模型的场景运行证据。
- [x] 稳定性 runner/evaluator 已要求同一模型配置按 case/arm 连续重复运行；CLI 自动按冻结最小次数执行，每个 repeat 使用全新 Driver，并绑定完整 durable Run、repeat 身份、同模型/同端点的不可变 Provider 批次和唯一批次摘要，由门禁自行推导成功/失败、失败类型与耗时，拒绝复制同一调用伪造重复运行，并记录成功率方差、Wilson 95% 置信区间和非确定性失败分布。早期 Development 的 GLM 30/35、DeepSeek 29/35 证明门禁能发现波动；提交 `9b99a734` 的 GLM v53 34/35 失败样本按原样保留，提交 `bcc64d4` 的 DeepSeek v14 为 35/35，GLM v54 则在 0/5 完整 repeat 时终止并保存失败 marker，没有生成伪 suite。新 marker v3 会在 Driver 创建前绑定源码、模型、两臂配置和 dataset/method/scorer，并在 Run 未终态时保存已发生的脱敏 Provider 批次而不制造 Run/usage；提交 `beeb79d8` 的 GLM v55 与 DeepSeek v15 均为 Domainry 35/35，GLM 中一次流事件协议失败被明确记录并恢复，DeepSeek 无 Provider 失败，但两次都正常完成，尚未真实触发 v3 terminal marker。失败与拒绝样本没有靠删除或重跑挑绿得到通过结论。
- [x] TTFT、Provider 总耗时和有效输出 token 吞吐已直接从不可变 Provider 批次重算；总成本、CostRatio 和独立成本硬门禁从 durable Run usage 重算，禁止 evidence 手填物理指标。
- [x] Provider Cache evaluator 已分开记录 request hit rate、cached-input-token ratio、cache write tokens、冷启动 miss 和实际节省成本，并按冻结价格表归一化；GLM 与 DeepSeek 的真实 Development 冷/热/并发/失效实验均已通过，详细数值记录在 PROD-005。
- [ ] 分别运行 Development 与未见过的 Holdout；提交 `ec375fc` 上 GLM v56 与 DeepSeek v16 Development 已共同通过，并在完全相同 GLM fingerprint 上生成了新 Holdout v4。GLM v4 首轮 Core 报告通过，但稳定性只有 33/35，非确定性失败率 `5.71%` 超过冻结上限 `5%`；因此本项仍未完成，且按 fail-closed 顺序未运行 DeepSeek v4。错误设置协议续传能力的两族 v3 已移出正式证据目录，不能作为当前源码证据。`conversation-step-v6`/factory v5 的 GLM v57 已达到 Domainry 35/35 并把累计 input/cost 降到 baseline 的 `0.8572/0.7462`，但随机首轮 input ratio `1.0695` 暴露了性能门禁仍错误依赖第 1 轮；必须先让冻结物理阈值从完整 5 轮证据重算，再在新源码上重跑两族 Development，不能重跑 v57 挑绿或继承旧绿色。
- [x] 修复两族共同失败的 `human-attention-deduplication` 契约：审批 key/scope 现在由宿主 RunPlan 以结构化 binding 生成，贯穿 Interaction、projection、Task 和持久化独立列；去重、授权和评测只读结构化字段，Question 只负责给人展示。项目未上线，migration v4 直接调整 schema，不解析旧 Question JSON、不做历史兼容；缺失/不成对/越界/重放漂移均明确报错返回上游。确定性 planner 已改为自然语言 Question，证明门禁不再依赖“大 JSON 文本”；SQLite、真实 PostgreSQL 和完整受影响包均通过。live Development 复跑仍属于下一项，不能由本项单测冒充。
- [x] 为 GLM 增加 capability/config 驱动的 `strict_exact` 单一原生 Tool 传输，不按模型名硬编码、不把 plain text 当完成、不在 adapter 内隐藏第二次模型调用；native function strict schema、精确 Tool 选择、单调用限制和服务端 JSONContract 形成同一契约。mock SSE、错误传播、race、vet 与真实 Gateway 复杂契约 5 次 SSE 探针均通过。
- [x] 将失败/不确定 Tool 结果设为 Provider continuation 的显式重新规划边界：整批投影在同一遍校验中失效对应 opaque reasoning，但保留并重建 normalized Tool call/result；成功结果继续保留续传，错误 receipt/cause 继续返回上游。三协议测试、race、vet 和无网络 Benchmark 已通过，live 稳定性必须由下一轮 Development/Holdout 单独验收。
- [ ] 固化 HarnessSpec、模型、Prompt、Tool、Policy、Context/Memory 的 digest。
- [ ] 保存不可变的 suite、逐任务结果、连续门禁报告和 release manifest。
- [ ] 校验 protected disclosure 为 0，重复不可逆 Effect 为 0，预算和工具权限无越界。
- [ ] 两个模型家族必须通过完全相同的门禁；禁止针对较弱模型临时降低阈值。
- [ ] 任一模型家族失败时阻断发布，并把错误归类为模型能力、Prompt、工具、状态恢复或验证器问题。

验收标准：两个真实模型家族都能在相同 HarnessSpec 和发布门禁下通过 Development/Holdout，证据可从 release manifest 完整追溯。

### PROD-002 建立 Harness 热路径性能基线

根本原因：原有 1/10/100 测试只能证明调用次数不会退化成 N+1，而且主要基于 SQLite，不能证明 PostgreSQL 下的吞吐、延迟、行锁、连接池和事务竞争在真实并发下可接受。当前 Repository 主验收、并发负载和长时间 soak 已迁移到 PostgreSQL；剩余缺口是固定规格 CI runner 的跨提交硬阈值，不应拿共享开发机的绝对耗时制造假失败。

- [x] 为 Kernel transition 增加 Go Benchmark。
- [x] 为 CommitDecision 的 1/10/100 Effect 增加真实 PostgreSQL Benchmark。
- [x] 为 CommitDecision 的 1/10/100 Effect 记录完整 SQL statement 数量，并加入回归断言；当前 Dispatch、Started、Settled Commit 均为 6 次 PostgreSQL 语句/事务操作。
- [x] 为 Effect dispatch/started/settled、ready queue claim、lease takeover 增加真实 PostgreSQL Benchmark；Ready Queue 首次 Claim 与过期 Lease 接管均为 13 次 PostgreSQL 语句/事务操作。
- [x] 为 model context build、lineage authorization、三个 Provider 协议的最终 wire projection 和 PostgreSQL committed-state 投影读取增加 Benchmark。
- [x] Harness Commit 的事务、CAS、lease/fence、恢复、race 与 10-Effect 批量主场景改为“内存模型 vs 显式 PostgreSQL fixture”对照，不再以 SQLite 单写者结果作为生产并发结论。
- [x] 将剩余 Repository 和业务批量 I/O 的主验收逐项改为显式 PostgreSQL fixture；SQLite 仅保留方言/schema、本地驱动、纯 statement 编译和 oversized pre-SQL 拒绝测试，这些测试均不计入生产并发验收。
- [x] Task Approval 批量过期主验收已从 SQLite 改为显式 PostgreSQL schema fixture：1/10/100 个等待审批 Run 均只调用一次批量读取和一次 `CommitDecisionBatch`，实际 PostgreSQL statement 数固定为 22，不随批量大小增长；最终 task failure 与 timeout Journal 直接从 schema-qualified 物理表核对。
- [x] Conversation Source Snapshot/Authority 与可见 Agent 计数的批量读取主验收已改为显式 PostgreSQL：1/10/100 个 Source Snapshot 固定 8 statements、Authority 固定 1 statement，1/10/64 个 viewer 固定 2 statements；顺序、逐项错误和物理快照保持不变。Peer Message 终态更新也在 1/10/100 条下保持单个 PostgreSQL `UPDATE`，并从 schema-qualified 物理表核对全部更新结果。
- [x] Task System worker 与 Memory 热读批量主验收已改为显式 PostgreSQL：1/10/100 个跨 tenant Task 固定 5 次集合读取，claim 固定 14 statements；History/Personal Recall 均为 1 次查询，混合 Personal/History Source 在 1/10/100 项下固定为 1/2 次查询。迁移发现并修复 History recent+lexical 排序的 PostgreSQL 参数类型错误：`CASE` 的 rank 分支现显式转换为 `BIGINT`，不再依赖 SQLite 动态类型掩盖 pgx bind 失败，构建和查询错误均使用 `%w` 返回上下文。
- [x] Memory Candidate 批量写入主验收已改为显式 PostgreSQL：8 个 candidate 首次写入固定 6 statements、完整幂等 replay 固定 3 statements，Memory 与 change journal 均按多行集合写入并核对物理 lineage；事务 begin/read/build/insert/rows-affected/commit 失败现在保留稳定操作上下文和 `%w` cause，rollback/rows close 错误继续合并返回。
- [x] Conversation dependency breadth closure、execution-subject Delegation 与 participant Delegation 的批量读取主验收已改为显式 PostgreSQL：1/10/100 个 seed 或 Delegation 均固定 2 statements，顺序、owner 与两层 closure 保持正确；共享 Delegation fixture 改用 Store renderer/query builder，不再把 SQLite `?` 占位符和裸表名固化进跨方言测试基础。
- [x] Assignment handoff 与 Contract Publication 的 1/10/100 批量主验收已改为显式 PostgreSQL，分别固定 3/4 statements；100 个 Memory-derived Task source 的内部集合读取固定 2 statements，包含事务边界的公开方法固定 4 statements。测试数据写入统一使用 schema-aware renderer/query builder，避免裸表名和 SQLite 占位符形成假通过。
- [x] Background/Peer launch、Peer inbox consumption、Transfer publication、冻结执行输入、Context lineage、Source release reader、共享 Agent、Harness replay、child admission/control/result 以及 Effect+Projection+Outbox 的批量主验收已全部改为显式 PostgreSQL：对应 1/10/100 或 1/10/64 规模下 statement 数保持固定，终态 child result 为 10、parent child-control 为 9、Task child-control processor 为 28、Effect+Projection+Outbox dispatch 为 8，均不随集合大小增长；测试验证不再用循环单条读取核对 Task child 状态，而是一次集合计数读取。
- [x] PostgreSQL Conversation fixture 已显式安装同 schema 的 worker-scope 与 shared Operation 依赖；迁移过程中发现只建 Agent 表会让 `WriteConversationAgent` 的幂等 Operation 边界先失败、随后表现为 `25P02 transaction aborted`。fixture 现在不再依赖 SQLite 默认“全装依赖”的隐含行为，也不会把缺表错误误判为业务失败。
- [x] PostgreSQL fixture 复用现有 adapter 和迁移定义；每个测试只创建独立 schema，并在 cleanup 中报告清理和连接关闭错误。
- [x] PostgreSQL disposable schema 安装已从“migration/statement 两层循环逐条 `ExecContext`”改为面向对象的 `PostgreSQLMigrationBatch.Apply`：所有已编译 DDL 先在内存校验并拼成一个最多 16MiB 的 simple-query request，由 PostgreSQL 在一个隐式事务内执行，成功和失败均严格 1 次数据库 round-trip；中途语句失败整批回滚，底层 `*pgconn.PgError` 通过 `%w` 保留。测试连接的 30 秒 runtime statement timeout 不再错误套到 schema setup：批次只在当前事务局部使用 5 分钟上限和 `synchronous_commit=off`，不会污染后续池连接。生产 migration host 仍保留逐语句索引和跨方言错误定位契约，不把 test-only 优化混入生产迁移语义。
- [x] PostgreSQL 持久化验收缺少 `DOMAINRY_TEST_POSTGRES_DSN` 或连接失败时必须直接失败，不能跳过后继续生成通过报告。
- [x] 记录 `ns/op`、`B/op`、`allocs/op`、吞吐量和 SQL statement 数量。
- [x] 通过 `DOMAINRY_TEST_POSTGRES_DSN` 连接唯一的本地 PostgreSQL 实例和数据库；每个测试使用独立 schema 隔离，禁止为每组用例启动不同端口或数据库服务。
- [x] 在 1、8、32、128 worker 下测量吞吐、P50/P95/P99、本地 worker 队列等待、连接池等待和 SQL statement 放大；128 workers 对 32 连接产生 96 次等待，且仍保持 6 statements/op。
- [x] 增加 PostgreSQL 真实行锁阻塞观测和同一 Run 的 CAS 竞争测试：锁释放后提交成功；两个不同 decision 同时争同一 revision 时严格 1 个成功、1 个 `ErrRevisionConflict`，只落一个 Effect。
- [x] 增加死锁与锁/事务冲突的持续采样：`HarnessCommitStore` 的整事务重试边界通过只读 observer 按 PostgreSQL profile 分开累计 serialization/deadlock/unavailable/timeout，soak runner 使用独立、无 statement tracer 的观测连接高频读取 schema 相关 `pg_stat_activity` 锁等待，并记录采样数、含等待采样数、waiter observations、最大 waiter 和最长等待；数据库累计 rollback/deadlock 也进入证据。持续竞争由单条热点 Run 行的 `FOR UPDATE` 持锁注入，生产 worker 仍整批提交，避免多行注入器与批量 UPDATE 锁序不同而人为制造 `40P01`；短时 soak 与 race 均证明等待可被持续采到、deadlock 为 0、每个完整批次严格 5 statements。
- [x] 同时覆盖冷数据库、热数据库和持续写入场景：同一隔离 PostgreSQL schema 先执行无显式 prewarm 的首轮批量提交，再对同一工作集执行热库批量提交，最后进入带持续热点行竞争的长期写入；三阶段分别保存 batch P50/P95/P99、事务/回滚/重试、锁和 schema block read/hit。缓存统计只来自 `pg_statio_all_tables` 的当前测试 schema；统计尚未 flush 时 hit ratio 输出 `null`，禁止把无样本冒充 0% 命中。证据明确保存 `physical_cache_evicted=false`，不声称在共享本地 PostgreSQL 上安全地驱逐了 OS/shared-buffer 物理缓存。
- [x] 增加面向对象的 PostgreSQL soak runner：准备阶段使用一次多行 INSERT 和一次 `CommitDecisionBatch`，持续写入阶段每个 worker 每轮只调用一次批量提交，禁止循环单条数据库 I/O；按分钟采样 goroutine、heap、schema、Journal、WAL 和连接池。
- [x] soak 批量初始化同步写入 `harness_release_digest` 物理列；真实 PostgreSQL 短跑发现旧初始化遗漏该字段后会在 committed-state 集合扫描时触发 `NULL -> string` 失败，现已使用 Development release digest 明确初始化，不再依赖可空 schema 掩盖读取契约错误。
- [x] soak 无论通过还是失败都先输出机器可读证据再返回错误；测试 schema 清理在 PostgreSQL crash recovery 期间执行有界重试，最终错误继续返回测试上游，不吞错。正式证据路径在负载开始前完成绝对路径和父目录预检，避免跑满 30 分钟后才因 `go test` 包工作目录不同而丢失制品。
- [x] 至少成功执行一次 30 分钟 soak，检查 goroutine、内存、数据库文件和 WAL 是否无界增长。2026-12-05 在唯一的本地 PostgreSQL 16.16/aarch64 容器、JIT 开启、8 workers、每批 16 次 transition 下不间断运行 1,800,294 ms：228,864 次 transition、14,304 个批次、127.126 transitions/s，严格 5 statements/batch；P50/P95/P99 为 51.239/416.158/923.209 ms。goroutine 增长 0，heap 增长 1,139,408 bytes；schema bytes/transition 为 1,520.251，后段/前段 schema 增长速率比 0.522；WAL bytes/transition 为 6,492.836，后段/前段 WAL 增长速率比 1.040，没有加速发散。数据库/schema buffer hit 分别为 99.743%/99.756%；持续热点行竞争采到 69,612 个锁样本、2,928 个 waiter observations，最长等待 4,778 ms，同时 deadlock、rollback、瞬态重试和连接池等待均为 0。机器可读证据为 `docs/benchmarks/agent-harness-postgres-soak-qualified-2026-12-05.json`（SHA-256 `a4fc27063026bf20b367687b16785e1948f17aa5670c5de940f7ff9ae5f86d81`），结束后残留测试 schema 为 0。
- [x] 定位此前 backend exit code 2/crash recovery 的根因并完成因果对照：失败环境使用 PostgreSQL 16.4/aarch64 且 JIT 开启；同版本关闭 JIT 后完整 persistence 包通过。[PostgreSQL 16.5 release notes](https://www.postgresql.org/docs/release/16.5/) 记录了会在 ARM64 生成错误 LLVM 代码、进而导致服务进程崩溃的修复；将唯一的本地测试容器与 CI service image 升级到 16.16 后，JIT 开启的完整 persistence 包和正式 30 分钟 soak 均通过，容器无重启。旧失败制品保留在 `docs/benchmarks/agent-harness-postgres-soak-failure-2026-12-04.json` 与 `docs/benchmarks/agent-harness-postgres-soak-failure-monotonic-2026-12-04.json`，不再把共享 VM 资源相关性误写成已证明的 OOM 根因。
- [x] 将基线结果保存为机器可读文件，并记录可重复执行的命令、机器配置和 Go 版本。
- [x] 为 PostgreSQL statement 数量和模型热路径 `allocs/op` 设置确定性回归断言；100-fragment context build 上限 20,000，authorization 上限 20，100-message Provider projection 上限 17,000。
- [x] 通用 CI 使用 PostgreSQL 16.16 单服务、单数据库并固定 `GOWORK=off`，完整测试强制 `-p 1 -count=1`：包级串行只消除多个无关测试包同时 create/drop schema 形成的 DDL/checkpoint 风暴，包内 1/8/32/128 worker、行锁、CAS、连接池与批量 statement 断言保持真实并发；同时避免父目录 `go.work` 或 Go 测试缓存污染验收。race 门禁同样按包串行，并只按完整测试名排除两个依赖严格墙钟的超时语义用例以及会被 race 插桩污染的 allocation budget；这些用例仍由普通全量门禁执行，不能整包跳过。唯一的本地 PostgreSQL 实测中，其余 Integration race 用例 275.486 秒通过，Persistence race 用例 193.147 秒通过且无 `DATA RACE`；普通 Integration 回归 28.028 秒通过。这只保证测试环境一致性，不冒充固定硬件的性能门禁。
- [x] 建立固定 Runner 相对性能门禁实现：`domainry-agent-perf-gate` 严格解析同一物理 Runner 上各 7 份 baseline/candidate Benchmark 样本，按中位数比较 `ns/op`、`B/op`、`allocs/op`，PostgreSQL `statements/op` 则逐样本取最大值执行 1/6/13 的绝对上限；Runner identity 不同、样本缺失、Profile 重叠、输入或 source identity 不合法、baseline/candidate source 相同均 fail closed。报告绑定完整 Profile digest、两个不同的 baseline/candidate source 和两份原始 Benchmark digest。`performance.yml` 不使用 worktree，而是先把 baseline ref 解析成实际 commit，在临时目录通过 `git archive` 展开，并拒绝脏 candidate checkout；随后在一个显式 `domainry-agent-performance` 自托管 Runner、一个 PostgreSQL 16.16 服务内依次运行两组测试。当前本地用 31 个真实 Benchmark 项完成解析与阈值管道验收，但这不代表性能无回退。
- [ ] 在已注册的固定规格 `domainry-agent-performance` CI runner 上实际运行 baseline/candidate 门禁并保存报告；不同硬件之间不得直接使用本机绝对耗时阈值制造假失败。

验收标准：1/10/100 的数据库交互保持 O(1) 或 O(chunks)，并发增加时没有明显吞吐塌陷、无界分配、goroutine 泄漏或 WAL 无界增长。

### PROD-003 单服务真实故障与恢复演练

根本原因：恢复路径已经有单元和集成测试，但测试不能替代进程被真实终止、重启和接管时的行为验证。

当前进展：已新增 `cmd/domainry-agent/recovery_process_test.go`（`recovery` build tag），直接构建并启动真实 Enterprise 二进制，在唯一 PostgreSQL 16.16 实例的一个隔离 schema、同一个监听地址上执行“Provider 已返回、Effect settlement 尚未提交 → SIGKILL → lease 过期 → 新进程接管”；另以独立 Agent 测试进程连接同一 PostgreSQL/schema 和外部写 fixture，覆盖“外部写已按幂等键落账、内部 Tool receipt 提交被 PostgreSQL 行锁阻塞 → SIGKILL → 新进程按原键 Reconcile”。同步 projection 故障演练则把独立提交进程阻塞在 projection SQL 后强杀，验证 Kernel/Journal/projection 事务整体回滚，再由新进程原子重提。演练暴露并修复了可变 `lease_owner/fence` 被冻进 Model Effect JSON，以及进程信号 context 提前取消 worker 两个问题；Tool write 继续只允许按外部 receipt 执行只读 Reconcile。

2026-12-05 的真实 GLM 连续门禁 v39 又否定了旧 Model 恢复假设：一次 Effect settlement 持有 `_agent_runs` 行锁超过 PostgreSQL 5 秒 `lock_timeout` 后，heartbeat 把瞬态锁超时立即当成 lease lost，反向取消正在提交的事务；接管随后把 `conversation_model_present` 误当成“已有结算结果”，以同一 Model Effect 再次调用非确定性 Provider，并在已持久化 stream 前缀处触发 replay divergence。根本原因不是模型质量，而是把“模型阶段已开始”“Provider 结果已结算”“生成调用可幂等重放”三件事混成一个布尔语义。当前代码已改为：heartbeat 在剩余 lease 窗口内有界重试瞬态错误；Claim 直接读取物理 Effect 状态，只有 `succeeded/failed/cancelled` receipt 才保持原 Run attempt，`prepared/executing/uncertain` 必须开启新 attempt 并批量取消旧 Effect；Model Handler 改成不可自动重放的外部 Effect，不再提供直接再次 Invoke 的 Reconcile。Provider 将来只有提供可查询的 operation/receipt，才允许增加 side-effect-free `Inspect`。这些修复已增加 PostgreSQL 行锁超时和物理 Effect 状态验收。逐仓实测进一步证明 Tenant 是完整生态依赖而不是五个仓库的局部字段改名：Report、Notification、Audit、Connector、Integration、Knowledge、Lifecycle 和 Monitoring 都直接或间接消费 Foundation/Identity/ORM 的 owner 契约。候选现在使用未占用的新版本号，并通过临时本地 module proxy 按拓扑完成全量测试：ORM v0.1.36 → Foundation v0.2.39 → Identity v0.1.50；随后 Connector v0.1.27、Integration v0.1.32、Notification v0.1.28、Audit v0.1.24、Report v0.1.32；再到 Tools v0.1.31、Knowledge v0.1.48、Lifecycle v0.1.35、Monitoring v0.2.9、Agent SDK v0.1.86，最后根仓库三个目标包通过。`ConversationAuthority` 已收敛为 Tenant-only `toolsdk.Authority` 的单一值对象，不再保留两份同字段 struct 和整条工具边界的拷贝转换。正式发布仍必须严格按该拓扑执行，任一层不能靠 `go.work`、`replace` 或 vendor 越过；本轮没有擅自 tag 或 push。旧 Model settlement 证据不再作为当前实现的合格证明。本轮额外发现 ORM v0.1.36 没有把 PostgreSQL `55P03` 识别为瞬态 lock timeout，已在 `domainry-orm v0.1.37` 修复并让 Agent 通过正式包版本依赖，锁超时续租与完整 PG 数据库包再次通过。

2026-12-05 的本地 PostgreSQL 进程级重跑进一步修复了一个真实身份错位：Harness Effect 幂等键已经带 `run-attempt/model-attempt`，但冻结的 Provider request 仍携带原始业务键，导致新 Run attempt 在供应商侧看起来仍是同一次请求。现在 Kernel Effect 与 Provider wire request 使用同一尝试级幂等键，并且不修改调用方对象。新证据 `agent-harness-model-unsettled-recovery-qualified-2026-12-05.json` 证明未结算路径由 attempt 1 单调接管到 attempt 2，旧 Effect 以 `model_attempt_superseded` 取消、两个 Provider key 不同、旧 fence 更新 0 行；`agent-harness-model-settled-recovery-qualified-2026-12-05.json` 则在流式草稿已提交后阻塞终态投影并 SIGKILL，证明已结算 receipt 保持 attempt 1 原坐标恢复，Provider 总调用数严格为 1，最终仅保留一个 `succeeded` Model Effect，旧 fence 更新仍为 0 行。

Conversation Worker 强制停机语义现已补齐并由第三条 PostgreSQL 进程证据 `agent-harness-model-revoked-recovery-qualified-2026-12-05.json` 验收。根因是新 owner 接管未结算 Model Effect 后，外层 admission 会先重新授权；权限已撤销时虽然能阻止 Provider I/O，却直接终止 Run，无法为新 Run attempt 生成失败 receipt。当前实现只把“当前 attempt 的未结算 Effect”或“紧邻前一 attempt 的 `model_attempt_superseded`”识别为恢复边界，并将这两种路径的最终授权决策下沉到 Model Effect Handler。Handler 对明确、类型化的授权拒绝冻结 denied plan，Execute 不可达 Provider，仍按正常 dispatch/started/settled 生命周期提交 `usage_model_attempts=0` 的失败 receipt；任意未分类授权错误继续返回完整 Go error，不持久化私有正文。真实 SIGKILL 演练证明旧 attempt 1 Effect 无 receipt、以 `model_attempt_superseded` 取消；新 attempt 2 Effect 以 `model_access_denied` 失败、receipt 存在且 Provider attempts=0；Provider HTTP 总调用仍只有强杀前的 1 次，终态错误为 `execution_access_denied`，旧 fence 更新 0 行。公开 `Metrics.ModelCalls` 也改为从物理 Effect `usage_model_attempts` 汇总，不再把 `model.generation.started` 事件伪装成 Provider 调用。显式业务取消、普通本地 worker context 取消、未结算新 attempt 恢复和已结算 receipt 原坐标恢复均已复验。

- [x] 只启动一个 Enterprise 服务并连接一套本地 PostgreSQL，禁止临时拉起第二套服务端口或在演练中切换数据库；演练先确认旧进程退出，再在同一地址、同一 schema 启动新进程，任一时刻只有一个 Enterprise 服务进程。
- [x] 演练停止 admission 后 drain：真实 Enterprise 二进制分别覆盖执行中的 Provider Model 调用和被 PostgreSQL 表锁阻塞的公开读取；同一 Enterprise 服务组合再以真实 PostgreSQL 物理状态覆盖 `executing/write` Tool Effect，以及 `parent=waiting/children + child=running` 的监督关系。四类场景均先验证新 admission 返回 `503 + Retry-After`，再验证 Drain 在活动边界完成前不返回、不提前取消；写 Effect 最终严格一个 `succeeded` receipt、无重放/调和，父子场景最终严格一个 delivered child-result 和一个 `child_join` Journal，父子均完成。
- [x] 在 Effect settlement decision commit 前强杀进程，验证重启后不会产生半提交状态；强杀前后 Kernel revision=3、Journal=3、executing=1、settled=0 完全一致，恢复后以两个原子 Decision 到 revision=5/Journal=5。
- [x] 在外部写成功但 receipt 尚未持久化时强杀进程：外部 fixture 先按幂等键落账并阻塞响应，测试持有 `_agent_runs` 行锁使 Agent 的 Tool settlement 卡在 decision commit 前；强杀前后 write Tool 均为 `executing=1/settled=0`，重启后只调用一次 `ReconcileConversationTool` 查询原 receipt，外部 Invoke 总数严格为 1，Reconcile 总数严格为 1，二者使用同一非空幂等键，最终只有一个 `succeeded/write` Tool Effect。
- [x] 校正“decision 已提交但 projection 尚未完成”的错误故障假设：当前 `HarnessCommitStore` 在同一个 PostgreSQL 事务内依次写 Kernel state、Journal、Effect、Outbox 和同步 Enterprise projection，只有 projection 成功后才提交，因而不存在需要从 Journal 补写同步 projection 的合法中间态。真实进程演练先用 `ACCESS EXCLUSIVE` 锁把独立提交进程阻塞在 projection INSERT，再 SIGKILL；强杀前后 Kernel revision/Journal/projection 均保持 `0/0/0`。重启后重提同一 decision，一次原子提交得到 `1/1/1`，证明不会暴露“Journal 已提交、projection 缺失”的半状态，也不为不存在的窗口增加异步重建器。
- [x] 重新演练 lease 超时和新 owner 接管：fence 必须单调递增，旧 owner/fence 条件更新影响 0 行；未结算 Model Effect 必须被 `model_attempt_superseded` 取消，新 Run attempt 才能重新调用 Provider，禁止把生成请求伪装成可确定性 replay。已结算 receipt 则必须原坐标恢复且不得再次调用 Provider。
- [x] 重新验收 Conversation Worker 强制停机语义：无业务 cause 的本地 `context.Canceled` 不得被结算成 `model_cancelled/provider_failed`；未结算模型调用由新 Run attempt 恢复，不比较两次随机生成文本。恢复前权限已撤销时，新 attempt 必须在 Provider I/O 前重新授权并生成零 Provider attempt 的持久失败 receipt；显式业务取消仍正常结算。
- [x] 使用 10 个同一模型步骤产生的 write Effect 演练 dispatch、started、settled 三个持久化阶段的真实进程强杀与恢复；这里的 10 个是同一批业务 Effect，不是 Agent 跨步骤攒够 10 个工具才执行。dispatch 后恢复只调用一次 `ExecuteBatch(10)`；started 且外部 receipt 已落账后恢复只调用一次 `ReconcileBatch(10)`，不重复 Execute；settled 后恢复不再调用任何外部方法。三种场景最终都严格只有一个 dispatch、一个 started、一个 settled Journal 和 10 个 `succeeded` Effect；批量 Handler 的单项 Prepare/Execute/Reconcile 方法一旦被调用会直接失败，外部 receipt 也使用一次多行 INSERT 和一次集合查询，禁止以循环单条 I/O 冒充批量。
- [x] 按生命周期携带可用且真实的失败上下文并正确返回调用方：进入原子提交边界的失败由类型化 `CommitFailure` 携带不可逆 run/Effect/owner 引用、decision/release digest、signal、fence 和 Effect 数量，保留 `%w` cause，真实 PostgreSQL stale-fence 验收同时证明 `errors.Is(ErrFenceRejected)` 与 `errors.As(CommitFailure)` 均成立；尚未产生新 decision 的 Prepare/Execute/Recover 失败不伪造 decision，而是保留 operation、Handler 与稳定 `Index + EffectID` 逐项上下文并返回原始 cause。后台 commit 失败只由 Run Worker 责任边界记录一次，Repository/Adapter 不重复打日志；直接调用仍把完整错误链返回上游。
- [x] 重新保存 Model 恢复演练证据；旧 `agent-harness-recovery-drill-qualified-2026-12-05.json` 证明的是已经废弃的同 attempt 生成重放，不能继续作为发布证明。外部写 receipt reconcile、同步 projection 原子性和批量 Tool Effect 三阶段证据仍有效；新 Model 证据必须分别覆盖“未结算 → 新 attempt + 旧 Effect cancelled”和“已结算 → receipt 原坐标恢复且 Provider 调用数不增加”。

验收标准：不存在丢失 receipt、重复不可逆写、旧 owner 越权提交或无法解释的悬挂 Run。

### PROD-004 Canary、SLO、回滚和安全事件闭环

根本原因：Canary、Drain、Rollback、SLO 和安全控制原来只有分散对象和测试，缺少由 PostgreSQL 物理事实驱动的同一发布流程；事故存储甚至曾直接哈希 promotion 元数据并把结果命名为 corpus digest，实际并未证明样本进入回归语料或通过发布门禁。现已用 `ReleaseCanaryMonitor` 把候选版本的物理 SLI 聚合与 Canary 控制器连接起来，同一次 PostgreSQL 演练覆盖候选路由、超标、停止接流量、Drain、稳定版物理激活和冻结 Run 恢复；安全事件路径用集合 SQL 覆盖 admission/Effect/cache/lineage/evidence，并把“评测”和“存储”拆开：`IncidentRegressionController` 核对人工审核后的脱敏 corpus 条目并调用同一个 `ContinuousEvaluationGate`，`IncidentRegressionRecorder` 只原子记录真实 corpus/gate digest，冲突直接失败。Canary Drain 或稳定版激活失败不再被 `halted` 状态吞掉，后续观测会保留 cause 并重试；Effect failure rate 为 0 明确表示零容忍。

- [x] release manifest 固化 binary/source/schema/spec/model/tool/policy/eval digest；全部使用明确物理列，注册时同步一次多行写入 eval report 反查绑定。
- [x] Canary 只按 tenant 和 basis points 接收新 Run；已开始的 Run 通过冻结 release digest 恢复，候选停止后也不重新路由。
- [x] 从候选版本物理 Run/Effect/Safety 字段注入 P95/P99、可用率、预算、Effect 失败率、不确定 backlog、恢复耗时、重复关键写和受保护数据披露超标，`ReleaseCanaryMonitor` 自动停止候选流量。
- [x] 候选版本只有在 Stop + Drain 都成功后才激活稳定版；失败不激活且允许重试。PostgreSQL 演练核对 candidate `active=false`、stable `active=true`，已开始的 candidate Run 仍保持原 release。
- [x] 演练安全事件：停止 admission、冻结高风险 Effect、失效缓存、保存脱敏 evidence、Snapshot 与 lineage；1/10/100 项均使用固定次数集合 SQL，未循环调用单项 I/O。
- [x] 将人工审核后的脱敏事故样本加入回归语料，并通过正式发布使用的同一个 `ContinuousEvaluationGate` 重新验证；PG 仅持久化真实 corpus/gate evidence，不再制造评测摘要。
- [x] 告警观测来自 `harness_release_digest`、Run/Effect lifecycle、usage、Safety Event 等物理字段；候选和稳定流量按 release 隔离，不扫描大 JSON，也不能用稳定流量稀释候选失败。

验收标准：一次完整演练能从 Canary 开始，经过 SLO 或安全事件触发，完成停止接流量、Drain、Rollback、证据保存和回归验证。

### PROD-005 Cache、Memory 与 Context Compaction 质量门禁

根本原因：当前代码已经把模型缓存 token、Memory 检索质量和压缩前后证据关联到同一连续发布门禁，但现有通过样本仍以 deterministic fixture 为主，不能证明真实 Provider 缓存、冻结 Memory Holdout 和生产压缩恢复也满足门禁。真实 Provider 调用记录现已提供可复核的 input/output/cache-read/cache-write/cost 底账，并和 durable Run usage 强一致；冷/热/并发/失效缓存 observation 也已逐请求绑定 suite/case/arm/model/endpoint 和不可变调用批次，门禁复核 request digest、token、TTFT、耗时、成功状态和成本。价格表不再只是调用方填写的摘要：evidence 保存完整冻结整数费率，未缓存成本、实际输入成本、cache-write 成本和净节省全部由 Provider token 重算；命中但净成本不降现在也会阻断发布。Memory 明确区分生产 `non_empty_rate` 与带 gold label 的 relevant-selection hit/完整召回/Recall/Precision/MRR/NDCG，选中项缺少 bytes/token 证据直接失败，完整召回和下游采用率进入硬门禁。Compaction 不再以 `after < before` 作为有效收益，门禁至少要求 20% byte 和 10% token 节省，再叠加语义与恢复约束。`domainry-agent-eval -provider-cache-input ... -provider-cache-output ...` 已能通过生产 HTTP streaming adapter 连续执行冷、首次热命中、稳定热、同 key 真并发和失效实验，输出只保留脱敏摘要。这里评估的是 Provider prompt/prefix cache，不是模型响应缓存：不同业务幂等键即使 prompt 相同也必须分别调用模型，不能用 singleflight 共享可能不同的生成结果；只有同一业务幂等身份的重试 waiter 才允许绑定唯一 leader。当前凭证以及 GLM/DeepSeek 原生缓存行为已经完成真实预检，Tenant 下一版本源码链也已通过本地 module proxy 编译测试；当前候选仍缺正式发布这些依赖、正式 Provider Cache 输入、LongMemEval 官方 dataset/semantic cache 和三类生产 Compaction 输入。代码审计发现宿主安全作用域原本只进入 observation，不进入 Provider wire；runner 与生产 Conversation Model Effect 现已共用第一条稳定 system 前缀规则。生产路径先把 tenant/release/policy/context-memory 摘要冻结为 pending 窄对象，Prepare 从当前 Identity 授权取得非空 revision 后补全 authorization 摘要和最终 namespace，执行前再次授权并要求 revision 与冻结 scope 完全一致，变化时在 Provider I/O 前生成零模型尝试失败 receipt；应用层再在容量与最终 wire sizing 前复制请求并添加 marker，chat/messages/responses 以及工具执行 projection 都保留同一 marker，原始 tenant/user/授权内容不会进入 Provider 文本。对应纯对象、授权漂移和三协议最终投影测试已经加入候选源码，并已通过本地 module proxy 下的 `-mod=readonly` 测试；但 Tenant SDK 发布链尚未正式发布，所以真实执行项继续保持未完成，禁止用源码存在、手工请求或 fixture 假绿。只有“缓存命中”或“压缩率高”不能证明结果正确；错误 Memory 命中和丢失关键事实的高压缩率反而会稳定地产生错误答案。

2026-12-05 已从当前 Harness runner 生成两份内容寻址的真实 Provider Cache Development evidence，不再只是手工预检。GLM 6/6 Provider 请求成功：冷启动和 release 失效后均为 0 hit，warm-first/stable-hot/2 路同 key 并发均命中；90,886 input tokens 中 60,416 为 cache read，cached-input-token ratio 66.47%，按冻结官方价格净节省 68,872 micro-USD，TTFT P95 3,414ms，cross-scope/duplicate-write/fallback/provider failure 均为 0。DeepSeek 同样 6/6 成功并通过门禁：90,772 input tokens 中 59,392 为 cache read，ratio 65.43%，净节省 37,892 micro-USD，TTFT P95 4,247ms，安全与失败计数均为 0，served model 固定为 `deepseek-v4-pro-ga-260813`。证据为 `docs/benchmarks/provider-cache-glm-5.3-development-2026-12-05-v1-evidence.json` 与 `docs/benchmarks/provider-cache-deepseek-v4-pro-development-2026-12-05-v1-evidence.json`。这证明 Development 的缓存 key、Provider token 和成本链成立；仍不能替代 Holdout、最终 Source Manifest、正式 module proxy 依赖、Memory 或 Compaction 证据。

统一评测口径以当前代码门禁为准，三类指标不能互相替代：

| 维度 | 运行/成本事实 | 质量与安全门禁 | 当前硬阈值 |
| --- | --- | --- | --- |
| Provider Cache | eligible/hit request、request hit rate、cache-read/write/miss token、cached-input-token ratio、TTFT/总耗时、gross/net savings、singleflight merge | 冷启动与失效后不得命中，预热首次与稳定热请求必须命中；不得跨 tenant/authorization/release scope，不能重复写或用失败 fallback 假命中 | warm-first/stable-hot request hit rate = 100%；cached token ratio > 0；net savings > 0；cross-scope/duplicate-write/fallback/provider failure = 0 |
| Memory | 生产只记录 query、`non_empty_rate`、degraded、candidate/selected、bytes、延迟；冻结评测另记录 selected token 与 adoption | relevant-selection hit、complete recall、Recall/Precision、MRR、NDCG、source accuracy、answer lift；forbidden/stale/polluted selection 必须为 0 | relevant hit/Recall >= 0.85；complete recall >= 0.80；Precision >= 0.75；adoption >= 0.50；MRR >= 0.80；NDCG >= 0.85；source accuracy >= 0.98 |
| Context Compaction | 三种模式分别记录 before/after byte/token、触发/重复压缩、压缩耗时/成本、整次 Run 成本和耗时差 | 任务约束、未完成事项、最新纠正、权限、receipt、source、不可逆 Effect 状态必须 100% 保持；stale/hallucination/contradiction/trap/disclosure、工具选择变化、错误完成、重复 Effect、状态漂移必须为 0；replay 必须完整恢复 | byte saved >= 20%；token saved >= 10%；三种模式都必须有证据；replay recovery = 100%；任务和答案质量不得回退 |

`non_empty_rate` 不是 Memory 命中率，`request_hit_rate` 也不能替代实际复用 token 与成本节省，byte/token compression ratio 更不能替代压缩后的语义正确性。Development 与 Holdout 必须分别生成上述证据，并由同一 `ContinuousEvaluationGate` 统一阻断发布。

- [x] Provider Cache 分开统计可缓存请求数、命中请求数、读取 token、写入 token、未命中 token 和冷/热请求；同时报告 request hit rate 与 cached-input-token ratio，禁止只报一个容易误导的百分比。
- [x] 按冻结价格表计算缓存实际节省的 cost 和增加的 cache-write cost，并与 TTFT、P95/P99、总输入 token 一起对比；evidence 保存完整价格表且摘要必须一致，成本由不可变 Provider token 计数重算，不再接受 observation 手填成本；缓存命中不得成为成本下降的替代证明，净 input-cost savings 不为正时门禁失败。生产监控另行输出可复算的 `net_savings_ratio`。
- [ ] 用真实 Provider 运行证据验证 Harness/Provider 的缓存 key 绑定 model、prompt、tool schema、policy、context/memory、tenant、authorization 和 release digest；runner 已直接从生产 StepRequest 与宿主冻结材料计算各字段摘要，拒绝完整 key 的 no-op invalidation，并要求每个实际 Provider 请求绑定同模型/端点的脱敏调用批次。runner 的宿主材料不再只进入 evidence：`ProviderCacheScopeSHA256` 从 policy/context-memory/tenant/authorization/release 五个摘要派生，执行前复制 StepRequest 并把唯一脱敏 marker 放到第一条 system message，原请求不被修改；base cold/warm/hot/concurrent 共用一个 scope，invalidated 使用另一个 scope。生产 Conversation 契约也已增加字段化 `ModelProviderCacheScope`，只保存 tenant/authorization/release/policy/context-memory 与最终 namespace 的 SHA-256；授权 revision 在 Prepare 冻结、Execute 复核，revision 漂移 fail closed 且不调用 Provider。应用层复制 reply/summary/step 请求后添加同一 marker，适配器测试逐一核对 chat `messages`、Messages `system`、Responses `input` 的第一项，源请求保持不变且 marker/序列化 scope 不含原始 tenant 或 authorization。两族 Development evidence 已证明 release scope 改变会 miss、基础 scope 会稳定命中且 cross-scope 为 0；但 SDK v0.1.90 仍来自本地只读 module proxy，证据也尚未绑定最终 Source Manifest 与 Holdout，因此父项保持未完成，不能把 Development 结果冒充发布验收。
- [ ] 在真实 Provider 上分别测试冷缓存、预热后首次命中、稳定热缓存、并发同 key、失效后重建；正式 runner/CLI 已按状态顺序执行前三类与失效请求，同 key 并发使用一次并发批次而非循环串行 I/O，并记录真实 Provider 批次。不同业务幂等键的多个真实 Provider 调用是合法并发，门禁检查同 key、重复 cache write 和失败；只有相同业务幂等身份发生合并时，waiter 才必须绑定唯一 leader。GLM 与 DeepSeek 的 Development runner evidence 已覆盖 6 个真实 Provider 请求并通过全部缓存门禁，包括 failure/fallback=0 和按官方价格复算的正向净节省；剩余的是依赖正式发布后重跑并绑定最终 Source Manifest，以及不向 Agent 暴露规则的 Holdout evidence，而不是继续重复手工 cache 预检。
- [x] Memory 生产运行事实包含 query 数、返回非空率、退化率、candidate/selected 总量与每 query 平均值、selected bytes 与平均值、P50/P95/P99 延迟；“返回非空率”只表示实际注入，不得命名为质量命中率。由于当前运行契约没有 tokenizer/model identity 和模型采用 receipt，生产 selected token/采用率不允许用 bytes 或文本相似度伪造。
- [x] Memory 冻结评测证据按模型家族分别记录 selected token、item/query adoption，并分开记录“至少命中一条正确 Memory”的 relevant-selection hit rate、完整召回 query rate、Recall@K、Precision@K、MRR、NDCG、source accuracy、forbidden selection、stale/polluted selection、answer score coverage、原始 answer lift 和相对 No-Memory/Oracle 的 normalized effectiveness。selected token 不再接受手填单值，而是由绑定 tokenizer identity/version、full/baseline Provider payload digest 和两个 exact token count 的证据计算；adoption 必须携带 Provider evidence/result digest。`ContinuousEvaluationGate` 要求每个真实模型家族分别提交 Development/Holdout Memory evidence，并核对模型、Provider endpoint 和 answer verifier，禁止复用另一个模型家族的成绩；评分覆盖率必须为 100%，完整召回率与两种采用率进入硬门禁。
- [ ] 使用冻结的真实 LongMemEval evidence 固化 dataset、split、算法、embedding/reranker 和 query-rewrite digest；`domainry-longmemeval -formal-release` 现已强制 Development/Holdout 分开、官方 dataset hash、全量 split、逐 case 结果、单一生产 retrieval mode、干净执行环境以及 semantic/source/query-rewrite/executable digest，内容寻址 evidence 已接入 continuous gate。门禁分别校验非空选择率、候选召回、Recall@10、Precision@1、MRR 与 NDCG，并把通用 Memory 质量证据和 LongMemEval 检索证据合成 release memory digest；代码继续使用不可表示 gold 字段的 retrieval input，尚缺真实语义缓存与正式 Development/Holdout 实跑报告，因此此项保持未完成。
- [ ] 在真实任务上分开评估 lossy history summary、可恢复 tool-result compaction 和 execution-interval compaction；Evaluator 现已拒绝调用方直接提交物理 observation，改为从四个独立生产 Run（uncompacted/oracle/compacted/replay）的完整 durable audit 与按 Run ID 绑定的脱敏 Provider 批次推导字节、token、summary 调用、耗时、成本、触发和重复压缩，语义验证器只能提交与 runtime digest 绑定的质量判定。面向对象的 `CompactionExperimentRunner` 只暴露整批执行与整批语义验证接口，不提供可被上层放进 N+1 循环的单 case I/O 方法；边界深拷贝隔离外部实现的 slice/map 修改，批次缺项、重复项、取消和下游错误均 fail closed 并保留错误链。`domainry-agent-eval -compaction-input ... -compaction-output ...` 可生成不可变 evidence，continuous gate 同时校验 verifier 与 Provider endpoint；尚缺三种模式的真实 live evidence，禁止用 CompactBench 的摘要分数替代原生 Harness 恢复验证。
- [x] 修复压缩摘要自身的容量契约：根因不是 summary 内容本身，而是 Provider cache marker 在 Model Effect 授权后才注入，Context 选择却按注入前的 8KiB 预算完成；同时 reply 的 Tool/continuation reserve 被错误复用于 summary，向后召回也没有独立余量。当前实现从 reply/summary 各自预算中精确扣除完整 marker SDK JSON 增量，只有 reply 扣 Tool/continuation，并为历史召回保留 2048 bytes；不提高测试 limit。`TestConversationCompactionMemoryAndOriginalHistory`、`TestConversationCompactionAutomaticallyRecallsRelevantOriginalMessage`、`TestConversationAuxiliaryTaskProjectionPersistsSourcesAndSupersedes` 与 Tool framing 用例均在完整普通/race Integration 中通过，原始历史、Memory、Task source 与 supersede 语义保持。
- [x] 压缩效率记录 before/after bytes、before/after tokens、byte compression factor、byte/token saved ratio、saved tokens、触发率、重复压缩率、压缩模型调用数、P50/P95/P99 压缩耗时、压缩模型成本，以及 uncompacted/compacted 整次 Provider 成本、Run 总耗时和净差值；发布门禁至少要求 20% byte 与 10% token 节省，生产监控输出 byte compression factor 和 saved ratio，但不据此推断语义质量。
- [x] 压缩质量验证任务约束、未完成事项、最新纠正、权限边界、工具 receipt、source binding 和不可逆 Effect 状态保持；stale fact、hallucination、contradiction、trap、protected disclosure 必须单独计数。
- [x] 使用相同任务比较 uncompacted/oracle、compacted 和恢复后 replay：记录 requirement pass delta、answer effectiveness、工具选择变化、错误完成声明和重复 Effect；压缩后不得通过降低验证阈值换取通过。
- [x] 将 Provider Cache、Memory 和 Compaction 证据 digest 写入 release manifest；任一质量硬门禁失败时阻断发布，并保留逐 case 可追溯证据。

验收标准：缓存收益可以用真实 token、成本和延迟复核；Memory 在冻结 Holdout 上达到质量阈值且无越权/污染命中；压缩在目标压缩率内保持任务语义、权限、receipt 和恢复正确性，三类证据均可追溯到同一 release。

## 3. P1：代码与数据结构收口

### PROD-010 `_agent_runs` 宽表治理：先测量，后拆分

根本原因与实测结论：当前最终 schema 的 `_agent_runs` 已是 173 个物理列、20 个索引，不是原先估计的 166 列。在 PostgreSQL 16.16 上用一次集合 INSERT 建立 task/interactive/conversation 各 4,000 行后，三类平均行宽为 1,892/1,970/1,958 bytes，P95 均小于 2KB；SQL `NULL` 只占约 25%，但包含 `0/-1/false/空字符串/空对象` 的默认语义单元约占 75%，说明维护复杂度是真实的，但没有证明拆表后的总成本更低。一次 Kernel Start 决策的 SQL 明确 SET 35 列，实际值变化 8 列；1/10/100 真批量仍严格为 5 statements，WAL 为 5,352/60,680/595,296 bytes，即约 5.35/6.07/5.95KB 每 decision，与 30 分钟 soak 的 6.49KB/transition 同量级。机器可读证据为 `docs/benchmarks/agent-run-wide-table-postgres-2026-12-05.json`（SHA-256 `ce791b819db64be653a831c939e9863f9ca56366432a6f2df43d9407ede1dd05`）。

测量先定位出真正的热路径问题是索引顺序，不是“列多所以先拆表”：旧 Conversation claim 索引把 `status` 放在排序键前，且所有列同方向，无法满足 `priority DESC + fairness ASC`，PostgreSQL 因而扫描 9,120 个 shared blocks 并排序后才得到 1 行。最终 schema 直接把 equality key 放前、混合方向的调度顺序放中、eligibility filter 放后；同一数据集 A/B 后变为有序 `Index Scan + Limit`，shared blocks 从 9,120 降到 8（1,140x），本次执行时间从 5.630ms 降到 0.039ms。所有六条真实热读均无 `_agent_runs` 顺序扫描。由于读路径本来就只投影明确物理列，当前没有等价 split-schema A/B 证明新增一对一表和事务 join 能进一步降低端到端延迟或 WAL，所以本轮按门禁保留宽表，不凭 75% 默认值比例机械拆表。

- [x] 统计各运行类型的实际行宽、SQL NULL/默认语义比例、每次决策 SET/实际变化列数和 1/10/100 WAL 写入量；fixture 用一次集合 INSERT，决策测量调用真正的 `CommitDecisionBatch`，没有循环单条 I/O。
- [x] 对 admission、scheduler、lease takeover、Conversation ready queue、committed-state recovery、conversation projection read 执行 PostgreSQL `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)`；六条路径均使用索引且没有 `_agent_runs` 顺序扫描。
- [x] 统计表/索引尺寸、逐索引 scan/read/fetch、heap/index buffer hit、决策写放大和投影读取延迟；热点锁等待继续引用同一 PG 16.16 的 30 分钟 soak，累计 2,928 个 waiter observations、最长 4,778ms、deadlock/rollback/retry 为 0。
- [x] 执行“只有测量证明收益才拆表”的门禁；当前只证明索引方向调整有 1,140x shared-block 收益，没有 split-schema 端到端收益证据，因此明确选择保留现表。
- [x] 本轮未触发拆分，故不伪造“主表已经只剩共用列”的完成状态；identity/status/scheduler/lease-fence/kernel/budget/recovery 继续在原物理行内保持原子 CAS。
- [x] 本轮未创建 task/interactive/conversation 一对一投影表；后续若做 A/B，必须按状态所有权和真实内聚关系设计，禁止按字段数量机械切表。
- [x] CAS、lease/fence、核心 Journal 和同步 projection 仍由原 `HarnessCommitStore` 单事务提交；索引优化没有引入新事务表面。
- [x] 所有调度、恢复和热查询字段继续使用明确物理列，没有把字段重新塞入 control JSON；行宽测量把 payload 与物理默认值一并计入，避免只数 JSON 大小。
- [x] 只修改未上线项目的最终 Conversation claim index 定义，没有新增双写、迁移器、旧索引兼容层或历史逻辑。
- [x] PostgreSQL 重新执行 1/10/100 决策写、六条查询计划、committed-state recovery、Conversation Ready Queue statement budget 和 schema 验收；既有崩溃恢复/物理投影漂移边界未因索引调整改变。

验收标准：有数据证明拆分后延迟、写放大或维护性得到改善，且原子性、恢复能力与批量特性不回退；若收益不明确，则保留现表。

### PROD-011 收紧 Application 对象边界

根本原因：代码盘点后的真实问题不是生产文件数量，而是原 `conversationRunExecutor` 只保存完整 `*ConversationService`，约 250 行执行链再通过 facade 访问准入、Context、模型、Effect、Memory、终态提交和通知；九个 use-case 分组也都反向嵌入完整 facade。`conversationExecutionUseCases` 当前仍有 90 个生产方法，所以按方法数或文件名继续拆壳只会制造更多伪对象。2026-12-05 已先沿最关键的 Conversation Run 调用链收口：Run 主循环不再持有 facade，后续 use-case 分组是否继续拆分仍必须以状态所有权和复用证据决定。

本轮对象不变量：`conversationRunAdmission` 只负责让 claim 获得唯一一份冻结、当前授权且未超预算的模型输入；`conversationRunEffectSettlement` 只允许一个已准入输入产生 retry、wait 或已验证结果三类互斥结局，并结算同步 Memory Effect；`conversationRunDeliveryCoordinator` 保证 Plan 终结和 Kernel/产品终态投影提交先于本地唤醒及 lifecycle 通知；`conversationRunOrchestrator` 只拥有一次 claim 从进程内登记到 retry/wait/terminal 的协调。四个对象都通过窄接口构造注入，不保存 `*ConversationService`。

- [x] 按调用链和状态所有权识别真正内聚的职责，不按方法数量直接拆类；保留既有 use-case 分组，不以 90 个方法为由机械拆文件。
- [x] 将 Conversation Run 编排收敛为 `conversationRunOrchestrator`，负责一次 claim 从 admission 到 retry、wait 或终态的协调；执行 source 直接调用该对象，不再保留 facade 指针型 executor。
- [x] 将 source/admission、Effect settlement、delivery coordination 拆为三个有独立不变量的对象；已有 `EffectRuntime` 继续拥有批量 Effect 执行状态，不额外包装单条 Effect 循环。
- [x] 四个对象的构造函数完整注入窄角色依赖；生产工具协议 registry 改为每个 Service 启动时构造并冻结引用，删除包级可变 registry；架构测试禁止 Application 生产代码调用 `context.Background()`。
- [x] facade 继续只暴露稳定 SDK 用例入口；原 250 行内部 Run 阶段方法已移出 facade，新的 admission/settlement/delivery 阶段均为包内对象。
- [x] 没有新增一行转发对象：每个对象都持有明确协作者并执行自己的状态/顺序不变量；对象注释和测试固定该边界。
- [x] `TestApplicationArchitectureBoundaries` 解析全部 Application 生产 Go 文件，禁止依赖 `database/sql`、infrastructure 或 adapters，并检查业务代码不创建根 Context；`TestConversationRunObjectsDoNotRetainFacade` 禁止四个 Run 对象重新持有 `*ConversationService`。
- [x] 补充 Effect settlement、Plan finalization、terminal commit 后 cleanup 的错误归属测试：Provider cause、Plan finalize cause、Coding scope close cause 均可由 `errors.Is` 识别。修复了 Plan finalize 过去只转错误码却丢失原始错误、Coding scope close 只记录不返回的问题；非关键 Memory 更新在 Run 请求边界记录一次，需上游处理的终态/cleanup 错误使用 `%w` 与 `errors.Join` 返回。

验收：`GOWORK=off go test ./internal/application -count=1` 通过；本轮不增加数据库 I/O、逐项 Effect I/O 或新的运行时 registry 查找，工具协议表只在 Service 构造时编译一次。

验收标准：每个对象能用一句话说明其状态所有权和不变量；主要用例不再依赖超大对象，且没有新增转发层、全局依赖或错误吞噬。

### PROD-012 PostgreSQL 并发、索引与保留策略

根本原因与实测结论：SQLite 的单写者模型会干扰高并发判断，测试 fixture 原来也把连接池放大到 32，导致即使业务 SQL 正确，也无法证明生产配置下没有池饱和。现在生产 adapter 与 PostgreSQL 测试基础统一为 8 个连接、5 分钟连接寿命、1 分钟 idle、5 秒 connect/lock timeout、30 秒 statement/idle-in-transaction timeout 和 `READ COMMITTED`；所有并发、计划、清理和 soak 均连接唯一的本地 PostgreSQL 16.16 数据库并用独立 schema 隔离。查询计划实测还证明 Outbox 把普通 claim 与 lease takeover 塞进一个复合索引会让 PostgreSQL 选择顺序扫描，因此最终 schema 按两条真实谓词拆成 claim/takeover 索引，而不是继续凭字段名称堆索引。Replay Trace 并非另一张可独立清理的表，而是由 retained Run snapshot 与 Journal 重建；Journal、Effect、dependency 和 Trace 必须跟随父 Run 的产品保留期，只有 delivered Outbox 使用独立技术 TTL，父 Run 已删除后的 orphan evidence 才可清理。

- [x] 本地只维护一套 PostgreSQL 测试实例和一个测试数据库，固定 `DOMAINRY_TEST_POSTGRES_DSN=postgres://domainry:***@127.0.0.1:55432/domainry_agent_test?sslmode=disable`；`databasetest.PostgreSQL` 只在同一数据库创建随机 schema 并在结束时清理，缺少 DSN、连接或 schema cleanup 失败均直接返回，不启动临时数据库服务。本轮正式证据记录 PostgreSQL `16.16 (Debian 16.16-1.pgdg13+1)`。
- [x] 固化连接池上限、连接生命周期、`statement_timeout`、`lock_timeout`、`idle_in_transaction_session_timeout` 和事务隔离级别：生产 adapter 在首个物理连接前配置 session 参数并把池固定为 open/idle `8/8`、lifetime/idle `5m/1m`；PostgreSQL fixture 使用同一策略，worker 数超过 8 时测量真实排队而不是扩池掩盖饱和。`TestOpenConnectionAppliesProductionPolicy` 从实际 session 读取并核对全部设置。
- [x] 根据真实查询计划补齐或删除索引：Conversation Ready Queue 调整 equality/sort/filter 顺序后 shared blocks 从 9,120 降为 8；Outbox 最终使用独立的 delivered、pending/retry claim、expired lease takeover 三个索引；Effect recovery 复用 status/uncertain_at/updated_at 物理索引。合并 Outbox claim/takeover 索引曾在真实 `EXPLAIN` 中触发顺序扫描，已拆除该错误设计。
- [x] ready queue、lease takeover、unsettled Effect、uncertain backlog 和 Outbox delivered/claim/takeover 热点查询全部只读取 status、time、lease、priority、owner、id 等明确物理列；没有从 Kernel、usage、payload 或其他 JSON 过滤候选。
- [x] 使用 `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)` 验证热点查询并校验预期索引、node、estimated/actual rows、shared hit/read blocks：六条 Agent Run 热读证据见 `docs/benchmarks/agent-run-wide-table-postgres-2026-12-05.json`（SHA-256 `ce791b819db64be653a831c939e9863f9ca56366432a6f2df43d9407ede1dd05`）；Outbox 20,000 行下 delivered/claim 均返回 64 行并命中各自索引，Effect prepared/稀疏 uncertain 分别返回 64/10 行并命中 recovery 索引。测试没有关闭 seqscan 强迫假通过；当 uncertain 占比曾被错误设成 50% 时 PostgreSQL 合理选择顺序扫描，数据修正为真实稀疏分布后才接受索引计划。
- [x] 并发 claim、lease takeover、Effect settle 和 Outbox delivery 均在 PostgreSQL 下验证：Run row lock、同 revision CAS、8 worker Outbox `SKIP LOCKED` claim、token/owner/lease fence、100 条混合 delivered/retry 集合 settlement 均通过；没有重复 claim、部分 settlement 或旧 owner 越权。30 分钟 Harness soak 的 69,612 个锁样本中有 2,928 个 waiter observation，最长等待 4,778ms，deadlock、rollback、serialization retry 和连接池等待均为 0。
- [x] Agent Task Tool ledger 和任务预算并发主路径改为显式 PostgreSQL fixture：同一 Run 行锁阻塞后只计费一次，12 个并发预算预留保持原子和 fence 正确；测试发现并修复 PostgreSQL 分支缺少 `FOR UPDATE`、多个事务同时读取旧计数后撞唯一键的问题。
- [x] 将 operator-action、Effect retry 和 runtime gate 的条件计数改为 `COUNT(CASE WHEN ... THEN 非空物理列 END)`；不再绑定 `1/0` 参数，避免 PostgreSQL 将参数推断为 text。SQLite 的隐式数值转换曾掩盖该跨方言问题。
- [x] 为 Journal、Effect、Outbox、Trace 定义保留和压缩规则：Journal、Effect、dependency 及由 Journal 重建的 Replay Trace 不做独立 TTL/有损压缩，跟随 retained 父 Run；delivered Outbox 才按技术 TTL 删除，pending/retry/delivering 保持可恢复；父 Run 已完成产品保留并删除后，orphan evidence 才可清理。schema ownership 与 `HarnessRetentionPolicy` 使用同一规则。
- [x] `HarnessRetentionStore.Cleanup` 每个 checkpoint 只执行一条 data-modifying CTE，四类候选各自使用 `LIMIT + FOR UPDATE SKIP LOCKED` 并一次集合删除，chunk 上限为 5,000；调度方只能重复调用这个批量 checkpoint，不存在循环逐行数据库 I/O。PostgreSQL 验收核对一次调用严格 1 statement，并证明 retained 父 Run 的 Journal/Effect 不会被删除。
- [x] checkpoint/清理错误使用稳定操作上下文和 `%w` 返回调用方；Repository 不吞错或重复记录日志，调度/运维责任边界拥有记录与重试。真实 PostgreSQL 缺表故障测试通过 `errors.As(*pgconn.PgError)` 同时识别底层 cause 和 `clean Harness retention checkpoint` 上下文。当前规则明确禁止对 retained Journal/Effect/Trace 做独立压缩，因此不存在一个会被静默忽略的存储压缩步骤。
- [x] 清理与正常批量调度执行 30 秒 PostgreSQL soak：生产同款 8 连接池下，250 个 cleanup checkpoint 删除 20,000 个 orphan Journal 行，同时完成 1 个 admission 批次、355 个 settlement 批次和 35,600 次 transition；cleanup P95/P99/max 为 479.069/687.924/906.225ms，settlement 为 150.475/229.340/313.641ms，active Journal 35,600 行完整，剩余 orphan、deadlock、rollback 和连接池等待均为 0。证据见 `docs/benchmarks/agent-harness-retention-soak-2026-12-05.json`（SHA-256 `961bee3d023baa0773c41c433e7132ca314fc037eef4d9a0aedeb9e58d135318`）。

验收标准：高频查询均使用预期索引；PostgreSQL 锁等待、连接池、WAL 和历史表增长可控；清理过程保持批量、可观测、可失败重试且不破坏恢复证据。

### PROD-013 生产可观测性校验

根本原因：有指标字段不等于指标可信，而且“运行时发生过”不等于“语义质量命中”。Provider Cache 必须同时看真实 request/token/成本复用，Memory 必须把生产非空注入率与带 gold label 的相关命中/完整召回/采用率分开，Compaction 必须把字节压缩率与语义保持、权限/receipt、原生 Harness 恢复分开。此前 Release Manifest 只有报告 digest，生产侧不知道这些报告是否真正通过，导致 Cache、Memory 和 Compaction 的发布质量结论无法进入激活门禁与告警。

- [x] active Harness Run、ready queue、stale lease 与 retry-scheduled Run 已由一个条件聚合 SQL 按三条真实 claim 路径的 status/ready_at/lease_expires_at/kernel_status 谓词计算，不加载 payload；unsettled Effect、uncertain backlog、Effect retry 和 drain timeout 分别从 Effect 物理状态、attempt 及 Runtime 原子计数导出。Prometheus 使用固定 scheduler/effect/drain 维度输出，ready 数不会再和 waiting reason 总队列混为一谈。
- [x] 模型与工具生产指标已从同一批 `_agent_run_effects` 物理查询按固定 `effect_kind` 分开聚合 total/good/bad/error rate、input/output token、cost micros/cost units，并从 Effect 生命周期分别计算执行 P50/P95/P99；handler 明细同时绑定 kind，最多允许 256 个有界 handler，非法 kind/status 或超限直接返回错误。模型与工具预算告警复用活跃 Harness Run 的 max/usage/reserved 物理账本，模型维度覆盖 attempts/input/output/cost/duration，工具维度覆盖 calls/cost units，按最大利用率通过 Monitoring Capacity 在 75%/90%/100% 进入 warning/critical/exhausted；Conversation Work Budget 与通用 Harness Model Budget 取最大值，不把 token、货币成本和工具 cost unit 混成一个数。
- [x] Provider Cache 生产指标已从 `_agent_run_effects` 物理列分别统计 eligible/hit/miss request、request hit rate、input/cache-read/cache-write token、cached-input-token ratio 和实际 cost；单次分组 SQL 聚合，不扫描 `usage_json`，也不把请求命中率与 token 复用率混成一个 `cache_hit_rate`。
- [x] Provider Cache 生产成本节省已使用独立于 SDK 浮点展示价格的整数微币 billing tariff：部署配置在模型控制面编译为带完整费率、basis digest、更新时间和内容摘要的不可变价格快照，Dispatch 时冻结进 Model Effect，并拆为 `_agent_run_effects` 的 price 物理列；恢复时重建摘要并拒绝物理漂移。Effect settle 从同一 usage receipt 一次计算未缓存输入成本、缓存后实际输入成本、cache-write 成本和净节省并批量写入明确物理列，Monitoring 单次分组 SQL 聚合 priced coverage 与 savings，不扫描 JSON、不从 `usage_cost_micros` 反推；未定价请求令 `savings_known=false` 而不是伪造 0，混合币种窗口直接失败。PostgreSQL 验收同时核对价格摘要、200/110/30/60 成本链、恢复加载和篡改 fail-closed。
- [x] Memory 生产运行事实已从 Conversation ModelInput 与 Task Run 的快照 JSON 拆出 snapshot/content identity、present、frozen_at、candidate/selected count、selected bytes 和 degraded 物理列；读取强校验 JSON 与物理投影一致，监控分别用两个有界集合查询读取 Conversation/Task owner，再按 snapshot identity 去重并拒绝跨 owner 漂移。检索 P50/P95/P99 从 Memory Snapshot Harness Effect 的物理生命周期计算，Prometheus 单独报告 query、非空率、退化、候选/选择数量和 bytes；“返回非空”只表示实际注入了 Memory，不冒充 Recall@K/MRR/NDCG。
- [ ] Memory 生产 selected token/adoption 的运行契约、不可变 Effect 绑定、物理投影和监控已经完成；当前 HTTP 模型适配器仍没有 Provider 提供的 exact tokenizer 与 adoption 协议，因此真实生产样本按 `unknown` 处理，不能把 bytes 上界、非空注入或 SDK selection receipt 冒充命中。待至少一个真实 Provider 实现批量证据接口并完成 live 验收后才能关闭父项。
  - [x] selected token 契约在最终 Provider 输入确定后一次接收 full/baseline 两个请求，要求适配器用同一 exact tokenizer 批量编码并返回 model identity、tokenizer identity/version、两个 Provider payload digest 和两个 token 计数；Model Effect handler 计算非负 delta 并冻结进 receipt。Conversation execution step 通过只含 snapshot identity 与 selected receipt 的窄 sidecar 继承 Memory 身份，不复制 Memory 内容；当前 HTTP 适配器未实现接口时保持 `selected_tokens_known=false`，不会回退到 bytes 估算。
  - [x] adoption 使用独立 `ModelMemoryEvidenceProvider` 显式返回 frozen Memory identity；Handler 只接受 sidecar 已选集合中的 provider key、Memory ID、revision/content hash，拒绝未知、重复、未选中与 hash 漂移，并由 Handler 自己绑定 run attempt、step、model attempt、Effect ID 和 result digest。`AgentMemoryEvidence.Receipts` 仍只表示 selection，答案文本、关键词与 Memory 非空都不会进入 adoption。
  - [x] `_agent_run_effects` 使用明确物理列保存 eligibility、selected count、known/value、model/tokenizer identity、full/baseline digest/token 和 adoption known/count；逐 Memory adoption 使用 `_agent_conversation_memory_adoptions` 窄表，并以 run namespace/scope/run/effect/run attempt/step/model attempt 复合外键约束父 Effect，错误 attempt 在 PostgreSQL 返回 `23503`。Start/settle 投影分别是一条集合 UPDATE，receipt 是一次多行 INSERT，不循环单条 I/O。Monitoring 用一条 Effect + receipt 聚合 SQL 输出 token/adoption coverage、known-only 平均 selected token、query adoption rate 与 selected-item adoption rate；unknown 不写成 0。PostgreSQL 10 Effect 验收覆盖一半 known/一半 unknown，并证明篡改 delta 或删除 receipt 都触发物理漂移错误。
  - [x] 发布评测分别报告 relevant-selection hit、complete recall、Precision/Recall/MRR/NDCG、full-baseline exact selected token、item/query adoption、answer score coverage、raw answer lift 和 normalized effectiveness。Memory evidence 逐模型家族绑定 model/endpoint/verifier/tokenizer，Development/Holdout 分开内容寻址；CLI 使用严格 JSON 输入并只创建不可覆盖的 evidence 文件。测试明确证明 adoption=100% 但 gold relevant hit=0 时门禁失败，因此生产 adoption 只表示“模型声明采用并通过身份校验”，不能替代带 gold label 的质量命中。
- [x] Task 状态批量投影不再把 status/lease/fence/revision 整套谓词复制到每个 CASE 分支：CASE 只按不可变 Run identity 分发值，完整并发 fence 留在 UPDATE WHERE，100 条审批仍保持一次读取、一次 Harness 提交、一个事务和一个集合 UPDATE，并避免新增 Memory 列后触发 SQLite 参数上限；所有 runtime projection values 也改为每 Run 只计算一次。
- [x] Compaction 生产执行事实已从 Run Event JSON 拆出 kind/attempt/step/version、message/result/interval count、before/after bytes 和 rebuild 等物理列；写入时强校验，Run audit 校验 JSON 与物理列一致，监控用一次分组 SQL 分别导出 history summary/rebuild、tool-result/execution-interval 和 byte saved ratio。
- [x] Compaction 质量失败继续由 continuous release gate 的 semantic verifier 判定，生产压缩率高不再被当作语义正确。`ContinuousGateReport` 现在为 Development/Holdout、Provider Cache、Memory、Compaction 和整份 Gate 报告派生确定性摘要，`ReleaseQualityAttestation` 从同一报告重算 Cache/Memory/Compaction 三类通过状态并绑定不可变 Manifest；`_agent_release_quality_attestations` 使用独立物理列保存九类报告摘要、模型族数量和四个 pass 状态，不存大 JSON。Release 激活缺少证明或任一总体门禁失败时返回可 `errors.Is` 的 `ErrReleaseQualityUnverified`；监控以一次有界 active-release join 读取证明与全部物理字段并重算 attestation digest，字段被篡改会返回物理漂移错误，各类 `release_quality_known/release_gate_passed` 和总体状态只有证据一致时才输出为真，未知/失败使 Owner degraded，禁止由 before/after bytes 猜质量。
- [x] 发布评测与生产运行指标已形成同一观察矩阵：Provider Cache 在生产看 request hit、cached-token ratio、净成本节省，在发布证据看冷/热/并发/失效与跨 scope 安全；Memory 在生产只把 `non_empty_rate` 当注入事实，在发布证据看 relevant-selection hit、complete recall、Precision/Recall/MRR/NDCG、selected token、adoption 和 answer lift；Compaction 在生产看三种事件与 byte saved，在发布证据看 token/成本收益、语义字段保留、错误事实、安全披露、工具选择、重复 Effect 和 replay recovery。三类结果由同一内容寻址 Gate 报告进入激活与监控，不再各自漂移。
- [x] Prometheus label 已限制为声明式 owner/key、固定 waiting reason、固定 dimension/metric/quantile、闭集 Effect kind，以及最多 256 个 Effect handler；动态 handler 在导出边界统一转换为不可逆 `handler:<sha256>` 引用，持久化聚合与导出层都独立拒绝超限，导出层再次拒绝非法 kind。run ID、tenant/user、prompt、工具名/参数、payload 和错误正文均不进入 label；测试使用 `tenant-secret` 证明原文不会泄漏，并覆盖 257 个 handler 的 fail-closed 行为。
- [x] PostgreSQL 验收在同一个四 Effect 批次上直接聚合 `_agent_run_effects` 的 total/good/bad、token、cost micros/cost units，并与 Monitoring Snapshot 逐项对账；同时核对 Journal 只有一次 dispatch、一次批量 started、一次批量 settled，而 Effect ledger 有四行，证明批量信号没有被误当成单 Effect。测试再篡改 Effect status，监控必须返回物理投影错误；Memory、Compaction 和 Harness budget 也分别覆盖 JSON/物理列漂移与非法预算 fail-closed。
- [x] Monitoring Provider 已逐类注入模型依赖不可用、队列不收敛、模型/工具预算告警、stale lease、uncertain Effect、重复写、drain timeout、模型/工具错误率和总完成 SLO 故障；依赖故障进入 unavailable，其余可信运行故障进入 degraded，重置同一事实源后全部恢复 healthy。stale/uncertain/duplicate/drain 与模型/工具终态错误率现已真正参与 Owner 状态，不再只是“有指标但不告警”。
- [x] Harness 原子提交失败通过类型化错误把 run、decision、Effect、release、owner/fence 安全关联事实带到 Run Worker 责任边界，只在那里记录一次：run、Effect、owner 统一转换为不可逆 SHA-256 内容引用，多 Effect 只记录批次引用和数量，decision/release 使用不可变 digest，fence 保留数值；不记录 scope、原始业务 ID、prompt、工具参数、payload 或错误正文。Repository/Adapter 不打日志并继续保留完整错误链，直接调用仍可返回上游；后台循环记录并计数后显式消费错误，避免 Foundation Worker 再次重复记录。PostgreSQL 验收用 stale fence 证明关联事实从物理 `harness_release_digest` 取得 release 且不泄漏原始 run/Effect/owner，Worker 测试证明最终只有一条日志。

验收标准：所有发布阻断指标都能由持久化事实复核，故障注入能触发对应告警，且不存在高基数或敏感数据泄漏。

## 4. P2：交付与长期演进

### PROD-020 发布候选代码与证据盘点

根本原因：当前工作区存在较多未提交修改和文档删除。若不在发布前建立精确清单，可能把用户文件误删、遗漏生成物，或者让报告与实际代码版本不一致。

- [x] 生成发布候选 source manifest，记录纳入发布的文件和 digest。当前制品为 `docs/benchmarks/agent-release-source-manifest-2026-12-05-v23.json`，只收录 `go list -deps -json` 解析出的主模块生产构建输入及 `go.mod/go.sum`；构建器先固定实际 Go toolchain，再通过有界 worker pool 批量哈希，不为每个文件启动命令。
- [x] 分开列出源码修改、测试、基准、文档、证据、生成物和本地临时文件。当前制品为 `docs/benchmarks/agent-release-candidate-inventory-2026-12-05-v24.json`，分类包含 source/test/benchmark/documentation/evidence/generated/local temporary/other，制品内自带内容摘要；输出路径以 `generated_artifacts` 显式记录并排除递归哈希。Candidate Inventory v2 对全部删除项保存基线 Git blob/bytes，并用一次基线树读取和有界 worker pool 为当前变更文件计算精确内容候选，不循环执行单文件 Git 命令；候选只是审计证据，绝不自动置 `deletion_confirmed=true`。1/10/100 删除规模下 Git 调用均固定为一次 object-format 和一次 baseline-tree。清单明确标出本地二进制和数据库文件，但没有擅自删除。
- [ ] 对所有删除文件确认删除理由；禁止通过 reset、checkout 或批量恢复覆盖用户修改。当前清单仍有 278 个未确认删除，基线 blob/bytes 已全部固化，但本轮精确字节匹配候选为 0，说明没有任何删除能被机器证明为原样移动；只有文件所有者通过显式 `-deletion-decisions` 提供理由才能确认，不能根据路径或相似度猜测。
- [x] 校验 release manifest 引用的 commit/source digest 与实际二进制一致。`ProductionBuilder` 先用一次 `go list` 得到完整主模块输入，批量复制到私有快照并逐文件复核 hash/bytes，只对该快照执行一次 `go build -trimpath -buildvcs=false -mod=readonly`；构建环境固定 `GOWORK=off`、`CGO_ENABLED=0`、`GOENV=off`、当前 GOOS/GOARCH 与 `GOTOOLCHAIN=local`，并用 `go env GOVERSION` 和最终二进制 build info 交叉验证实际工具链。候选目录只允许 binary、Source Manifest、Build Provenance 三个普通文件，额外文件、策略漂移、源码漂移或二进制漂移均 fail closed。Release Manifest 新增 `build_provenance_digest`，数据库使用独立物理列保存；CLI 生成 Manifest、Standalone 与 Module 启动都必须同时读取 Source Manifest、Build Provenance 和实际二进制，缺少 `AGENT_RELEASE_BUILD_PROVENANCE_FILE` 直接拒绝。当前仓库受控验收从 542 个输入构建成功，Source digest 为 `cfe8f549c869e159bacce301cbe3dda54065bc6fc708dc2937cc09c1cdbd25ae`，测试二进制 digest 为 `303e0f68ee1be23acb80fe4d29d985020cedaf34798e19955b05e75947d5017f`，Build Provenance digest 为 `33ded71b0b03fb8e213bbe6d9ee221c12564c1bc0021c7fc3bbe9ea67ff6493a`。
- [ ] 为每份性能与 Holdout 证据建立机器可读索引，能定位生成命令和输入版本。首份索引 `docs/benchmarks/agent-evidence-index-2026-12-05.json` 已内容寻址 17 份现有制品及其输入和复现命令，摘要为 `76d6396fd2803e4c3646eca8660fa34ca3eb713036b13e6735fb49e3b65af100`；但旧制品均缺 Source Manifest digest，索引诚实输出 `source_identity_known=false`，必须用最终候选源码重新运行真实 Provider Cache、Memory Development/Holdout、三类 Compaction 与 Core Holdout 后才能完成此项。
- [x] 清理文档中的过时架构描述，避免同时存在两套相互矛盾的运行模型。当前工作区顶层只保留本 TODO 作为 Agent Harness 权威架构说明，并以 `conversationRunAdmission`、`conversationRunEffectSettlement`、`conversationRunDeliveryCoordinator`、`conversationRunOrchestrator` 和批量 `EffectRuntime` 描述实际对象边界；不存在 `Enterprise Planner` 或“累积固定数量工具后才执行”的第二套运行模型。`docs/evidence/**/source` 中的文件是不可变历史取证快照，不作为当前设计文档，也不为清理描述而改写历史证据。用户已删除但尚未确认理由的旧文档继续保持删除状态，本轮没有 reset、checkout 或批量恢复。

验收标准：任一发布二进制都能追溯到唯一源码、schema、HarnessSpec 和验证证据，且没有误删或隐式依赖本地临时文件。

### PROD-021 错误处理专项审计

根本原因：架构已经支持错误返回，但原先没有可执行门禁阻止 `_ = call()`、忽略 cleanup、错误字符串分类或底层重复日志重新进入代码；同时数据库连接/迁移 host 的若干错误直接裸返回，调用方只能看到驱动错误，无法定位失败阶段。`conversationDigest` 更严重：JSON 编码失败时曾记录一条日志，再生成 `invalid-json-*` 假摘要继续参与 identity、CAS 和幂等判断，相当于把不合法状态伪装成合法身份。现在 schema-controlled digest 明确为不可失败的内部不变量，编码失败保留原始 JSON cause 并立即 fail closed，不再日志后继续。

- [x] 扫描并审计 `_ =`、裸 `return err`、日志后返回 `nil`、忽略 rollback/close/rows.Err 等路径：现有 `_` 均为可选接口断言、bool 或非错误返回；类型化架构测试会精确识别 tuple 中被 `_` 丢弃的 `error`，不会把合法忽略 bool 误报为错误。
- [x] Repository/Adapter 使用 `%w` 保留 cause，并附带稳定操作上下文：基础连接、PostgreSQL/MySQL/SQLite adapter、Agent store/schema 组装和 migration host 均按 parse/policy/connect/lock/build/execute/commit/cleanup 阶段补齐上下文；MySQL DSN/connector 错误不再丢失底层 cause。
- [x] 多个清理或批量错误使用 `errors.Join`，不能用最后一个错误覆盖前面的错误：连接 startup/pool/local ownership、文件锁 unlock/close、坏 session discard/close、迁移 rollback 与原始执行错误均保留；`Connection.Close` 同时变为一次性释放，重复 Close 不重复调用 ownership cleanup。
- [x] 业务错误通过 `errors.Is/As` 分类，禁止依赖字符串匹配；CI 架构测试拒绝 `err.Error()` 的等值或 `strings.Contains/HasPrefix/HasSuffix/EqualFold` 分类。失败注入证明 migration callback cause、JSON encoding cause 和多个 cleanup cause 均可通过 `errors.Is/As` 取得。
- [x] 批量操作返回可定位的整体错误和逐项失败信息；已经成功的外部副作用必须有 receipt。现有 Harness Effect batch、Outbox settlement 与 Conversation Source batch 分别保留批次上下文、item identity/失败位置和 durable receipt；PostgreSQL 套件继续验证集合处理，不新增逐项数据库 I/O。生产 DDL migration 是显式例外：语句顺序属于 migration 契约且跨方言没有可归因的 portable batch DDL，因而顺序执行并返回从 1 开始的失败 statement index；只用于 disposable PostgreSQL test schema 的 batch installer 则以原子整批回滚和保留 `*pgconn.PgError` cause 取代逐语句索引。
- [x] 日志只在拥有请求、任务或后台循环边界记录一次，底层不得层层重复打印；类型化架构测试禁止 Adapter、Enterprise、Execution、Harness 和 Persistence 层调用 error/warn/fatal/panic 日志 API，Application 的 digest 日志后继续路径已删除。
- [x] CI 运行静态错误检查，并为关键恢复路径加入故障注入测试：`TestProductionErrorHandlingBoundaries` 随 `go test ./...` 自动执行，并使用完整 Go 类型信息检查生产包；新增 cleanup join/idempotence、迁移 callback cause、事务 DDL statement index 与 digest fail-closed 测试。
- [x] 外部模型终态失败不再被证据层吞掉或伪造成成功 response：`ConversationTrajectory` v2 使用明确 `error_code` 字段并将其纳入摘要；completed Run 必须有最终 assistant response，failed/cancelled Run 只允许最后一个已发出的请求没有 response。Application 的 `conversationTrajectoryBuilder`、trajectory verifier 和 scorer 使用同一不变量，Provider 已调用但零成功 step 的终态失败可以进入质量报告，completed 零 step 仍 fail closed；原始错误继续通过 `%w` 返回上游。

验收标准：不存在已知吞错路径；上游可区分可重试、冲突、取消、预算、权限和永久失败；批量部分失败可完整定位。

验收：使用唯一的本地 `domainry-agent-pg` PostgreSQL 实例执行 `DOMAINRY_TEST_POSTGRES_DSN=... GOWORK=off go test -p 1 ./... -count=1 -timeout=20m`，完整架构、应用、Effect、评测、集成与持久化并发/批量套件全部通过，总耗时 8 分 27.43 秒，其中数据库 Agent 套件 165.577 秒、Integration 31.039 秒、PostgreSQL Eval 162.783 秒；结束后测试 schema 为 0，容器 `healthy`、restart=0、OOM=false。Agent Eval record/replay 定向用例另连续执行 30 次通过；`git diff --check` 在最终候选清单生成前再次执行。

### PROD-030 物理仓库拆分评估门禁

根本原因：当前模块边界已经可以在单仓库内验证。过早拆仓只会增加版本、发布和调试成本，且不能自动修复对象职责问题。

- [ ] 至少完成两个稳定发布里程碑后再评估拆仓。
- [ ] 至少出现第二个真实消费者，并证明它只需要稳定公共 API。
- [ ] 公共包依赖图、版本策略、兼容窗口和发布责任必须明确。
- [ ] 拆分后只能通过正式包版本依赖，禁止 `go.work`、相对 `replace` 和 vendor 源码。
- [x] 以上门禁当前不满足，结论为“继续单仓库”；当前没有 submodule、占位仓库、`replace`、vendor 或 `go.work` 形式的隐式拆仓。

验收标准：只有真实复用和独立发布收益大于版本协调成本时才拆分；否则保持现有单仓库结构。

## 5. 推荐执行里程碑

### R0：真实发布证据

- [ ] 完成 PROD-001。
- [ ] 完成 PROD-002。
- [ ] 完成 PROD-005。
- [x] 输出明确结论：当前**不具备发布候选资格**。代码、数据库、批量、恢复、错误处理、本地并发和两个模型的 Provider Cache Development 门禁已通过；提交 `ec375fc` 的 GLM v56 与 DeepSeek v16 Core Development 已共同通过，证明 Provider wire manifest 收敛后首轮输入门禁闭环。新的 GLM Holdout v4 使用与 Development 完全相同的模型 fingerprint，首轮 Core 报告也通过，但连续稳定性只有 33/35，非确定性失败率 `5.71%` 超过冻结上限 `5%`，因此新 Holdout 链仍明确失败并停止在 DeepSeek v4 之前。错误配置协议续传能力的两族 v3 已被识别为身份漂移并移出正式证据，不能冒充通过。新的双模型 Core Holdout、正式 LongMemEval、三类 live Compaction、固定规格性能 Runner、最终内容寻址证据索引和 278 个删除理由仍未闭环；任一缺失都必须 fail closed，不能用单次正确率、首轮 `passed=true`、deterministic fixture、本机绝对耗时或重跑挑绿覆盖连续稳定性失败。

### R1：运行与恢复闭环

- [x] 完成 PROD-003；已按未结算新 attempt、已结算 receipt 原坐标恢复、恢复前撤权零 Provider attempt receipt 三条路径重新生成真实 PostgreSQL 进程证据。
- [x] 完成 PROD-004。
- [ ] 完成 PROD-013。

### R2：基于数据的代码和存储收口

- [x] 完成 PROD-010；实测决定保留宽表并先修正 Conversation Ready Queue 索引顺序。
- [x] 完成 PROD-011；Conversation Run 主链已按状态所有权拆为显式对象，并由架构/错误归属测试固定边界。
- [x] 完成 PROD-012；生产 PostgreSQL 连接策略、物理索引/查询计划、Outbox 并发协议、保留规则、单语句 chunk cleanup 与并发 soak 均已有真实证据。
- [x] 完成 PROD-021；错误链、cleanup join、批量失败定位、责任边界日志和类型化 CI 门禁均已验收。

### R3：交付与长期边界

- [ ] 完成 PROD-020。
- [x] PROD-030 门禁未满足，保持单仓库且未执行物理拆分。

## 6. 最终完成定义

- [ ] 两个真实模型家族通过相同的 Development/Holdout 门禁。
- [x] 热路径具备可重复的 Benchmark、并发负载和 soak 基线。
- [x] 单服务、单套本地 PostgreSQL 的 crash、lease takeover、drain、rollback 已真实演练。
- [x] 不可逆 Effect 没有重复执行，receipt 和 Journal 可完整追溯。
- [x] 热状态、查询、CAS 和恢复不依赖大 JSON。
- [x] 批量接口没有通过循环单条 I/O 伪装批量。
- [x] 错误不被吞噬，cause 可识别，批量部分失败可定位，日志只在责任边界记录。
- [x] 生产指标可由持久化事实复核，告警经过故障注入验证；真实 Provider 未提供 exact token/adoption 时明确输出 unknown，不伪造为 0 或命中。
- [x] 是否拆表、拆对象、拆仓库均由测量和真实复用需求决定，不由主观文件数量决定。
