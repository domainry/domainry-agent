# 持久会话（Conversation v1）

会话支持可选的 [文档检索](knowledge.md)，以及 `conversation.execution.v1` 工具执行扩展。当前 Web Module 已装配时间、计算、历史检索、原文读取、个人记忆与待办工具，以及 `ask_user` 和持久化确认 / 核查流程；工具按权限与已挂载能力开放。

会话附件保留私有原文件存储、管理网页、授权下载和 PDF / DOCX / XLSX 在线预览，见[原件预览验收](testing-2026-09-11-original-preview.md)。除用户明确把受支持图片作为本次消息内容发送外，Agent 不自动解析源文件、不缓存解析正文，也不通过模型工具读取或提取本地附件正文；旧解析实现已删除，见[移除与升级说明](document-parsing.md)。检索及知识内容读取由 Connector 提供，现有 `knowledge_extract` 只处理它返回的受权文本。会话附件的远端索引与检索接入进度以 [K07](agent-capabilities-todo.md) 为准。

Runtime 宿主已接业务目录、记录、关联、动作及流程；各项能力与验收状态以[能力清单](agent-capabilities-todo.md)及对应记录为准。纯文本模型继续兼容。

## 和原有能力的区分

| 能力 | 用途 | 入口 / 存储 |
| --- | --- | --- |
| Interactive | 单次业务理解、候选路由、结构化结果 | `/agent/runs`、`/agent/sessions` 和 `_agent_runs` 中的 `interactive` 记录 |
| Conversation | 用户持续聊天、历史上下文、个人记忆、摘要、运行恢复 | 新 `/agent/conversations` 和专用表 |
| Task | 后台业务任务和受控工具执行 | TaskRunner、`_agent_runs` 中的 `task` 记录和 Host Ports |

Conversation 不调用 InteractiveRunner，不依赖外部 Provider 保存 session。纯文本路径发送我们组装的 `system/user/assistant` 消息数组；配置工具宿主后，通过可选 `ConversationAgentModel` 多次发送模型步骤和实际工具结果。工具参数完整结束并校验后才执行。凭证、授权策略和 Provider 原生续接状态不会作为工具参数或浏览器公开数据。

SDK 提供可选的 `ConversationBinding.Conversations()`，不在旧 `Binding` 上增加必需方法。SDK 持有类型、HTTP Action/route 清单和 Repository 接口；当前 SDK 源码和契约测试是精确接口依据。Agent 持有应用服务、SQL、后台执行和传输实现。Runtime 从 Binding 获取并挂载新增的 `conversations` HTTP Adapter。

## 存储与隔离

Migration 3 创建 typed `_agent_run_steps`，以 `record_kind=step|tool_call|step_sources` 保存模型步骤、工具调用回执和冻结来源，并在宿主唯一 `_schema_migrations` 中登记。Module 使用宿主数据库，SaaS 使用自己的 Agent 数据库，均调用 Agent 自己的迁移并通过现有 ORM 生成 SQL。步骤输入、模型指纹及原生续接块保存在内部记录；Run 的 `steps` 只返回有界的公开执行视图。

Migration 4 增加 `_agent_conversation_interactions`，保存问题、确认、核查记录及幂等答复。相同调用的确认与核查分别保存，核查不会覆盖原来的批准凭据。

Todo 模块只维护 `_agent_user_todos`；网页操作的幂等回执由 Foundation 统一维护在 `_operations`，并与待办变更处于同一事务。迁移继续通过宿主唯一 `_schema_migrations` 账本执行。删除来源会话不会删除个人待办或网页操作回执；来源引用不授予查看原会话的权限。

| 表 | 保存内容 |
| --- | --- |
| `_agent_conversations` | 标题、归档标记、记忆开关、修订号、消息序号、当前 run、当前摘要 |
| `_agent_conversation_items` | typed 原始消息、模型输入、摘要、运行事件以及任务计划、协议和完成历史 |
| `_agent_runs` | `task`、`interactive`、`conversation` 三类运行的幂等键、状态、claim、租约、fence 和有界 payload |
| `_agent_tasks` | `task`、`follow_up_state`、`follow_up_event` 三类当前态；task payload 是当前计划、完成态、协议和跟进范围的唯一权威 |
| `_agent_user_memories` | 用户显式保存的个人偏好，支持修改、停用和删除 |
| `_agent_run_steps` | typed 冻结模型步骤、step sources、原生续接块、工具调用与结果账本 |
| `_agent_conversation_interactions` | 绑定 run / step / call 的等待事项、工具版本 / 参数摘要、答复和有效期 |
| `_agent_conversation_forks` | 独立分叉的来源运行、稳定事件边界、轨迹摘要和仅供服务端装配的受权历史快照 |

任务计划版本以 `task_plan` item 追加到 `_agent_conversation_items`，协议和完成历史分别使用 `task_agreement`、`task_completion`；当前版本只保存在 `_agent_tasks` 的 task payload。跟进观察状态和可 claim 的投递事件使用同一张表的独立 `record_kind`，所有任务查询、claim、容量统计和 CAS 都显式按 kind 隔离。

所有查询使用 `owner_key = SHA256(JSON([runtime_id, workspace_id, user_id]))` 隔离，子记录同时匹配 conversation ID。哈希是隔离键，不是内容加密。角色改变不清空个人会话。HTTP 身份来自宿主认证上下文，不能从 JSON 或查询参数指定其他用户。

SaaS 的一个 API key 对应配置的一个 `AGENT_SAAS_RUNTIME_ID`；请求中的 Runtime ID 必须匹配。独立可执行程序还绑定一个明确的 Identity 工作区及应用，所有会话 RPC 检查该工作区。浏览器通过 Runtime 的产品接口访问，不能持有 SaaS service key 或自行发送授权身份。当前未实现一个 SaaS key 服务多个 Runtime 的映射。

网页与 Runtime 的会话应用宿主必须提供 SDK `ConversationExecutionAuthorizer`，或者由 `ConversationOptions.ExecutionAuthorizer` 显式提供；缺少时延迟装配失败，worker 不启动。该端口独立于工具：纯文本回复和摘要也需要检查当前主体。当前 `send`／`resume` HTTP Action 要求有效登录主体，未声明独立角色权限；宿主按相同规则重新解析当前用户及角色，工具、答复确认和资料权限仍分别评估。显式恢复／答复在原事务内保存当前角色，后续 worker 重新检查；用户、工作区、原请求和写范围不变，重复请求不更新运行身份。

执行授权检查最多占用 5 秒，失败或拒绝停止后续工作，分别保存 `execution_authorization_unavailable`／`execution_access_denied`，不持久化宿主原始错误或凭证。新授权不会豁免冻结历史、资料和工具结果的来源复核，也不回滚已完成的外部动作。独立 SaaS 经公开 Identity SDK 完成服务发现、契约摘要校验及逐次主体解析；缺少绑定配置时在启动 worker 前失败。Module 的立即装配与延迟装配均要求模型配有执行授权端口。实现与验证见 [C03 验收](testing-2026-09-11-execution-authorization.md)。内部服务构造器仍保留测试／旧内部调用的兼容入口，不能作为生产组合入口；无 Identity 的 playground 只允许监听字面量回环 IP，不提供生产用户权限。后续计划触发仍按 G 项开发、接同一执行边界并验收。

删除会话使用修订号。Agent 先在自己的事务内删除会话、消息、run、输入快照、摘要、事件、步骤、调用及交互记录并保存幂等回执，再通过 Knowledge 的公开生命周期端口清理附件引用；失败可按同一请求回执恢复，不跨 owner 共用事务。个人记忆独立删除。归档可恢复且不清除消息；已归档、没有活动 run 的会话进入 `agent.dialog.v1` 保留策略，清理前将完整执行图（包括步骤结果、工具外部响应和事件）归档，修订或工作区变化会阻止过期清理。Knowledge 持有的附件和另存副本不随 Agent 保留任务直接删除，由 Knowledge 的用户删除流程按来源、共享成员和远端清理回执处理。交互有效期只关闭待处理事项，不删除历史。

## 执行、幂等和恢复

创建会话必须提供 `client_id`；发送消息必须提供 `client_message_id`。同一个键和同一内容返回原记录，同一个键换内容返回 409。发送在一个事务里写入用户消息、queued run、事件及会话的 active run。

每个会话同时只有一个活动 run，新消息冲突返回 `agent.conversation.busy`。不同会话可并发。工作线程用数据库领取 queued 或租约过期的 running run；每次领取递增 fence，定期续租。完整回复、终态事件和清除 active run 在一个事务内提交。

通常状态为 `queued → running → completed / failed / cancelled`。工具运行也可进入 `waiting_user`、`waiting_confirmation` 或 `needs_reconciliation`。等待释放租约、增加 fence，保留会话的 active run；迟到的 worker 无法继续推进执行。取消同样立即增加 fence，禁止新步骤、工具和正式回复；原在途调用的回执有下述受限补存入口。failed/cancelled 只有在仍为最新处理且交互未被拒绝、取消或过期时才能 resume；已核查或仍待核查的外部操作按账本恢复，已完成操作不重放。completed 不能 resume。

网页根据持久工具回执另行展示实际结果，回复保存成功不会把失败调用标成成功。SDK `completion=accepted` 表示流程等写入请求已受理，业务是否完成以具体查询结果为准；`effect` 来自可信工具定义。未完成的模型步骤和调用有对应恢复入口，继续复用原 Run 及幂等回执。已有确定失败回执时，“准备修复这项失败”生成引用原会话／运行／步骤／调用的新草稿，清除整类写授权，用户核对后发送；不会改写旧回执或覆盖现有草稿。旧处理记录保持独立，只有最新运行提供继续入口。实现及验收见 [E05 实际结果与恢复](testing-2026-09-11-execution-outcome.md)。

`ask_user` 必须独占一个模型步骤，答复保存为原始用户消息，同时配对原工具调用的结果并作为 user 消息交回模型；模型看到补充或纠正后才能规划后续步骤。浏览器通过 `POST /agent/conversations/{conversationID}/runs/{runID}/respond` 提交 `interaction_id`、`client_id`、`expected_revision`、`decision`，回答另带 `answer`。decision 分别为 `answer`、`approve`、`reject`，参数不能在确认请求中修改。同一答复重复提交复用结果，不追加第二条消息；改变答复返回冲突。

答复入口使用独立的 `agent.conversations.respond` 权限；批准 / 回答前检查工具版本和当前权限，worker 继续执行前再检查一次。批准凭据由服务端加载，浏览器和模型不能自行提交凭据。宿主使用可选 `ConversationInteractionAuthorizer` 决定答复权限。问题 / 确认默认有效期 24 小时，`ConversationOptions.InteractionTTL` 可调整，最长 7 天；独立清理循环及提交入口都检查有效期，过期后 run 失败并解除会话占用。核查记录不自动过期，通过 resume 查询实际结果，通过 cancel 停止处理。

确认可包含服务端冻结的 `operations` 列表，最多 20 项具体剩余写操作。用户可仅批准当前项，或明确提交 `decision=approve, scope=listed_operations` 一次授权列表中的各项。每项绑定本 Run／步骤／调用、工具版本、动作与完整参数；服务端在同一宿主事务保存各项授权记录，`authorization_id` 关联原组合确认。没有列表时提交该 scope 会被拒绝。默认空 scope 保持原单项行为，重复响应改变 scope 属于幂等冲突。

范围内调用使用已保存的精确授权继续执行，Identity、资源、来源及宿主额外要求仍重新检查。模型后续追加调用、修改参数或目标，不能使用原范围；新请求也不继承。用户补充或确认前刷新／重启、批准响应丢失及后台租约恢复均已验证，实际 Runtime 批量业务写入与网页证据见 [C04 操作范围验收](testing-2026-09-11-operation-scope.md)。

回复调用之前冻结输入快照。进程重启、租约恢复和手动 resume 都复用该输入及幂等键，即使个人偏好已经修改。冻结之前中断则重新组装；已提交摘要可继续使用。模型服务是否支持幂等由模型服务决定：异常恢复可能重复产生模型费用，但 fence 防止重复提交回复。纯文本路径恢复时使用当前模型配置；工具路径还会核对步骤保存的模型配置指纹，变化时拒绝直接续接。

默认每个服务实例 2 个工作线程、30 秒租约、每 10 秒续租、1 秒检查队列、每轮最多 5 分钟。Agent 在自己的数据库事务内限制每用户 8 条、每工作区 128 条 queued，并限制每用户 2 条、每工作区 2 条 running；后台任务与计划触发任务使用同一 queued 容量，等待用户／确认的 run 已释放 worker，不计 running。工作区 guard 将计数与入队／领取串行化，`owner_key`／`workspace_key` 索引用于当前记录，升级前没有 workspace key 的活动记录只在排空前兼容读取。达到入口上限返回稳定的 429 `user_queue_full`／`workspace_queue_full`；worker 跳过已占满执行槽的用户或工作区，继续领取其他工作区，并通过可选 SDK `ConversationCapacityProvider` 返回当前用户／工作区的 queued、running 数。关闭服务会取消本地请求，保留未完成 run 供租约到期后恢复。

Module 可用 `ConversationOptions` 覆盖四项配额；环境装配对应 `AGENT_CONVERSATION_MAX_QUEUED_PER_USER`、`AGENT_CONVERSATION_MAX_QUEUED_PER_WORKSPACE`、`AGENT_CONVERSATION_MAX_RUNNING_PER_USER`、`AGENT_CONVERSATION_MAX_RUNNING_PER_WORKSPACE` 和 `AGENT_CONVERSATION_WORKERS`。非零配额必须由实现 SDK `ConversationCapacityRepository` 的 Agent 存储承接，不能退回进程内计数。独立 SaaS 使用同名环境配置。

取消表示停止后续处理，不是撤销已经提交的业务效果：

- 取消事务保留 completed / pending 回执，把已开始且没有结果的写调用标记为 uncertain，并同事务保存工具事件和取消状态。尚未开始的调用显示 `not_started`；未返回的读请求显示 `interrupted`，不推断远端业务已回滚。
- 本实例取消对应 attempt 的 Context；其他实例通过续租失效停止。原取消响应与新一次 resume 并发时，不会取消新的 attempt。知识 Connector 沿已有 `Call(ctx) → RoundTripHTTP(ctx) → NewRequestWithContext` 传播停止信号。
- 工具返回后以独立的 5 秒收尾 Context 保存实际回执。SDK 内部账本记录最近调用 / 核查的 lease owner 与 fence；仅在 Run 仍是该租约直接对应的 cancelled 状态时允许补存。结果与事件同事务提交，Run 保持 cancelled；不同用户、工作区、执行者、已恢复、租约接管或已删除的记录不能使用旧回执写入，已完成结果不能被替换。
- 这个例外仅用于回执。存储内的个人事项等事务写操作继续检查有效运行租约，取消后不得创建效果。旧账本没有执行者 guard 时，迟到结果不获准直接覆盖，需要按原核查路径恢复。
- 取消后的未知写结果在用户明确 resume 后走 Reconcile，不通过重新 Invoke 猜测结果；原先完成的调用只读账本。迟到回执可以在处理记录中刷新查看；取消时尚未形成的 assistant 回复不进入正式历史。

当前 Connector SDK 提供 Context 停止 I/O，以及独立的幂等、核查、补偿契约，没有通用的远端任务取消能力。
停止当前请求不会自动调用取消订单、删除事件等业务补偿，也不会撤销已受理的 Workflow 实例。
增加其他 Provider 时按其真实契约提供停止能力，不能把关闭 HTTP 连接或请求超时当作外部操作失败的证据。
实现、边界和网页验收见 [B06 取消验收](testing-2026-09-10-cancellation.md)。

## 图片消息

消息继续保留原 `message` 文本字段，并可附加有序 `content`／`content_blocks`。浏览器只提交图片附件 ID 和 `auto`、`low` 或 `high` 清晰度；服务端从 Knowledge 的会话私有附件读取当前元数据，冻结会话、文件名、媒体类型、字节数、SHA-256 和修订。当前支持 PNG、JPEG、GIF、WebP，每条消息最多四张、每张最多 16 MiB。图片扩展名和实际媒体签名必须一致。

图片字节不进入消息、模型输入、步骤、任务、分叉或轨迹的持久 JSON。每次模型调用和重试前按当前主体重新授权下载，核对冻结元数据、修订、字节数和 SHA-256，再只在内存请求中装入原件。历史恢复、摘要和会话分叉沿用相同流程；权限撤回后历史消息隐藏图片块，后续模型请求停止。委派任务保存准确来源运行引用，接收方同时需要当前来源发布、执行阅读和发布者附件权限；单独知道附件 ID 不构成访问权。

模型目录必须明确声明 `image_input=true`。未声明时，包含图片的前台消息、后台任务、委派和分叉在调用提供者前拒绝。Chat Completions 使用 `image_url` 数据 URL，Messages 使用 base64 `image/source`，Responses 使用 `input_image`；三种请求均不会携带附件 ID、来源会话、文件名、摘要或修订等内部元数据。页面支持发送前预览、移除、仅图片消息和历史图片显示；跨主体共享图片只展示已授权来源说明，不生成可复用的私有下载地址。实现及验收见 [K05 图片输入](testing-2026-09-16-k05-image-input.md)。

## 受限 Code Mode

宿主实现 SDK 的 `ConversationCodeHost` 后，Agent 可按当前配置把固定 `run_code` 工具加入模型目录。它属于 Agent 执行控制面：SDK 定义协议，Agent 决定可见工具、授权、确认、预算、回执、恢复和公开投影，Runtime 只运行程序。业务工具及外部连接仍由 Tools／Integration／Connectors 等 owner 提供；受限进程不持有这些宿主、凭证或数据库句柄。

当前 Runtime 为每次调用启动同一发行程序的隐藏 worker 命令，使用全新临时目录和空环境。Lua 只开放基础值、表、字符串和移除随机数的数学库；不开放文件、Shell、环境变量、网络、时钟、模块加载、字节码、元表修改或跨次状态。源码、日志、返回值、嵌套深度、值数量、工具次数和总运行时间均有界，超时会硬终止进程。代码必须返回一个 JSON 兼容值，可通过 `log(value)` 写入有界过程信息。

`tools.<key>(arguments)` 只对应当前模型步骤已经冻结且仍可用的工具。每次调用先创建稳定的 `parent_call_id + dispatch_index` 子账本，再进入普通工具的主体和来源检查、当前目录／定义复核、参数 Schema、动作授权、精确确认、调用预算、实际执行与结果校验。页面和轨迹把子调用按顺序展示在 `run_code` 下，子调用结果不会逐项塞回模型历史；模型只收到外层的最终 JSON 与日志。

等待确认或结果核查会释放 worker。继续时重新运行无状态程序，并按运行、父调用和序号重建同一个子调用 ID；已完成结果只读回执，未知写入使用同一幂等键调用 Reconcile，不再次 Invoke。用户取消会终止代码进程和当前子调用，已完成、未开始、读取中断与写入未知继续分别保存。实现及验收见 [K04 受限 Code Mode](testing-2026-09-15-k04-restricted-code-mode.md)。

## 完整编码执行环境

K08 与 K04 分开装配。K04 的 `run_code` 是一次性、无文件／Shell／网络的 Lua 数据处理器，用于组合本步骤已有业务工具；K08 是 Runtime 显式启用的本地编码工作区，提供 12 个固定工具：文件读取／字面搜索／带版本写入／精确编辑，PTY 打开／输入／读取／关闭，后台进程启动／读取／停止，以及 LSP 定义／引用查询。`domainry-tools` 继续拥有业务记录、日历、邮件、Web、MCP、报表和分析等可复用工具注册及适配，不持有工作区、终端、进程或语言服务；编码宿主属于部署执行基础设施。

部署通过 `runtimehost.Options.AgentCodingWorkspace` 显式提供已有工作区根、固定 Shell 和按扩展名登记的语言服务命令。未配置、OS 沙箱不可用或 Agent Profile 未选择对应工具时，编码目录不发布。文件 API 使用 `os.Root` 限制相对路径和符号链接逃逸，只读取普通 UTF-8 文件；读取返回完整文件 SHA-256，写入／编辑必须提交该版本，创建使用 `missing`，过期版本拒绝。文件替换在根内落临时文件后原子改名，并保留原权限位。

当前 Darwin 宿主用 `sandbox-exec` 启动固定 Shell、PTY、后台进程和 LSP：环境仅保留受控 PATH／HOME／TMPDIR／locale／TERM，禁止网络及工作区外写入。PTY 最多 8 个、后台进程最多 32 个，每项都绑定 runtime／workspace／user／conversation／run；输出保留最近 2 MiB并用字节游标分页。确认等待期间会话继续存活，运行完成、取消或服务关闭时终止整个运行范围。进程创建和终端输入等写调用用原幂等键恢复；运行时回执丢失时返回未知，不重新执行。LSP 每次查询启动部署登记的固定命令，验证 UTF-16 位置能力，发送实际 `didOpen` 内容，只归一化工作区内定义／引用位置。

这些工具进入 Agent 原有链路：当前执行主体复核、准确 `agent.conversation_tools.coding_*` 动作权限、冻结 Profile、输入／输出 Schema、写操作单项或运行写范围确认、调用预算、持久回执、取消和结果重授权。Identity 权限只允许使用能力；没有持久确认或明确冻结写范围时，写文件、打开／输入终端、启动／停止进程都不会执行。处理记录把路径和版本、终端／进程 ID、命令输出、状态、退出码以及 LSP 位置显示为结构化结果。需要长期成果时，Agent 仍须通过既有 `artifact_create`／`artifact_edit` owner 保存和导出，不把工作区文件冒充成果。实现及验收见 [K08 完整编码执行环境](testing-2026-09-16-k08-coding-environment.md)。

## 外部平权 Agent 协议

外部进程或服务中的 Agent 以普通 `ConversationAgent` 配置进入现有目录；它与本地 Agent 使用相同的委派、要求版本、消息、交付、验收和撤权模型，不产生另一套“子 Agent”资源。配置只保存 `domainry-peer` 协议版本与协商能力，不保存远端地址、凭证、远端模型或工具。外部执行器通过当前产品公开入口并以既有 Identity 会话调用；服务端将调用身份与委派冻结的执行主体逐项核对，任务 ID、Agent ID 或用户／工作区不匹配时不能查询、认领或报告。

协议 v1 提供三个操作：按 Agent 查询当前执行主体可见的待认领／运行／待停止委派，使用完整能力快照认领任务，以及按事件游标报告进度并确认已读取消息。认领生成稳定 session ID；`client_id` 提供幂等重放，改变同一请求内容会冲突。事件序号必须连续，每批最多 16 项，当前任务投影保留最近 128 项并通过 `events_complete=false` 明确较早事件已截断。事件只接受有界摘要、阶段、工具名、详情、用量和进度；它们是外部执行观察记录，不会授予本地工具、Skill、模型或业务权限。

能力在 Agent 配置、委派任务和认领请求之间精确匹配，分别声明插话、取消、恢复、结构化输出和执行详情。没有插话能力时不能向运行中的外部 Agent 追加消息；没有取消或恢复能力时对应控制直接拒绝；没有结构化输出能力时不能创建带结果 Schema 的委派；没有执行详情能力时外部报告不得提交工具事件、详情或用量，页面显示“协议未提供过程详情”。最终 assistant 文本从不冒充过程轨迹。

取消或暂停先把任务标记为 `stop_requested`。外部执行器必须报告 `cancelled` 并确认效果为 `none`、`known` 或 `unknown`；在此之前不能恢复。效果未知仍要求人工核查，不能直接重跑。恢复创建下一 attempt，保留原事件追溯但清空旧 session；本地 conversation worker 在所有扫描路径跳过外部任务，避免本地和外部同时执行。

任务完成还要求接收方通过现有 `deliver` 动作提交与当前 brief／agreement 绑定的正式交付；带 Schema 的委派继续校验结构化数据。只有已保存交付后，外部 `completed` 事件才能完成任务；委派方随后按原验收与分歧流程接受或退回。页面读取的是同一委派详情，可看到外部认领状态、协商能力、已报告过程、消息消费、停止确认和正式交付。实现与真实双用户 HTTP、Module、SaaS、SQLite 和页面验收见 [K07 外部平权 Agent 协议验收](testing-2026-09-16-k07-external-agent-protocol.md)。

公开操作：

| 方法 / 路径 | 行为 |
| --- | --- |
| `POST /agent/external-agents/assignments/query` | 按当前执行主体和 Agent 查询受权委派 |
| `POST /agent/external-agents/tasks/{taskID}/claim` | 精确协商能力并幂等认领 |
| `POST /agent/external-agents/tasks/{taskID}/reports` | 按游标追加过程／终态事件并确认消息 |

## 会话分叉与轨迹回放

完成的普通会话运行形成稳定边界后，可读取、导出或对照它的请求、响应、上下文边界和工具轨迹，也可从该边界创建独立会话。每次操作都重新检查当前会话管理／执行读取权限、来源图、工具结果和注册上下文权限；授权撤回后，先前可读的轨迹、导出、回放、对照和分叉都会拒绝。轨迹包含实际模型可见消息、完整公开工具定义、录制响应、工具调用／结果和分项摘要，不包含 Provider 原生续接状态、凭证、确认材料或授权证据。

三种模式有明确边界：`display` 只展示保存记录，`model_fixture` 返回与保存请求逐项配对的录制响应和工具结果，二者都不调用模型或工具；`live_rerun` 只创建一个没有活动运行的新会话，用户发送新输入后才执行。新会话与来源会话平权，`fork` 字段只保留来源会话、运行和事件边界用于追溯。服务端把旧工具调用和结果转成标记清楚的历史数据，并在每次装配子会话上下文时复核来源轨迹摘要；旧调用不会因分叉或继续对话自动执行。实现与验收见 [E09 会话分叉与轨迹回放](testing-2026-09-15-e09-conversation-fork-replay.md)。

## 历史上下文与压缩

上下文组成：固定系统指令 → 开启的显式个人偏好 → 历史 locator → 高密度语义账本 → 规则／任务辅助投影 → 最近执行结果 locator → 摘要覆盖范围以后的原始消息 → 当前用户消息。只有宿主实际开放 `history_search` / `history_read` / `execution_read` 时才注入对应 locator；locator 是服务端检索元数据，不是模型生成的事实。

默认按序列化消息数组的 **UTF-8 字节数** 控制输入预算（64 KiB），不把字符数冒充精确 token 数。接近 70% 时尝试压缩旧消息，尽量保留最近四轮及当前问题。短历史在硬预算内可直接回复。

压缩只截止于完整的 assistant 消息，不压缩当前用户问题。主层是高密度 semantic ledger，用上一版记忆、上一版辅助投影和本批原始消息重写。它不写叙事性摘要，而用 `FACT`、`ENTITY`、`DECISION`、`CANDIDATE`、`RULE`、`TASK` 等短标签和分号分隔的原子关系，在相同预算内保住更多事实、实体属性、归属、精确数字和标识、候选映射、决定及其替代关系、规则和任务。第二层只是规则／任务的 source-linked 辅助投影，用来降低这两类高频变化状态的过期风险；事实、实体、归属、决定和候选映射不再重复塞进结构化层。辅助模型提出带来源的 delta：

```json
{
  "handoff": "当前目标、进展和下一步",
  "retain_ids": ["未变化的当前记录 ID"],
  "updates": [
    {
      "op": "upsert",
      "kind": "task",
      "subject": "OPS-10",
      "relation": "workflow",
      "value": "OPS-10 is Blocked under Tobias by SEC-2.",
      "source_seqs": [42],
      "target_id": "普通更新时指向被修改的当前记录",
      "replaces_id": "可选；改名或重分类时指向当前记录"
    }
  ]
}
```

宿主要求上一版每条辅助 record 恰好被处理一次：未变化就把 ID 放进 `retain_ids`；普通变化或删除用 `target_id` 指向旧记录并沿用宿主 relation key；只有明确改名或重分类才用 `replaces_id` 生成新 key。模型不需要复刻旧的 `subject/relation` 字符串来命中同一关系。遗漏、重复保留以及同一条记录既保留又更新都会使辅助草案失效，避免模型漏看修正时静默沿用旧值。宿主同时验证每个 `source_seqs` 都属于本轮被压缩的原始消息；新关系按 `kind + subject + relation` 生成稳定 48-bit relation key，并以 `relation key + 最新来源序号` 派生记录版本 ID。同一关系的新版本自动写入 `supersedes`。通过校验后，宿主只保留 `rule` 和 `task`；模型不能直接写持久化结构，也不能引用窗口外来源。记录正文必须自包含，因而删减时可以整条删除，不会留下半条规则或丢失主体。

持久化继续使用 SDK 现有 `ConversationSummaryContent`：`goal` 保存高密度语义账本，数组只保存紧凑的规则／任务辅助记录；来源和 `supersedes` 都计入同一个 4 KiB 预算，不藏在未计费 metadata。语义账本优先使用预算：超限时先删除完整辅助记录，仍超限才按词边界缩短账本，绝不截断单条记录。格式版本为 4；旧版本明确拒绝，不提供迁移或兼容分支。

旧语义账本、辅助投影与一段完整新历史共同生成下一版；记录 `previous_id`、`through_seq`、输入哈希和模型。每批进行两次模型调用：主调用生成语义账本；辅助调用生成规则／任务 delta。辅助输出无效时丢弃辅助投影，但不会否定已经有效的主记忆。后续组装从 `through_seq` 后继续，避免同时重复注入旧原文。长历史分批处理，每批最多读取 1,000 条、整轮最多 127 次压缩，并受执行超时约束。原始消息始终是 source of truth；语义账本负责广覆盖历史问答，辅助投影负责易过期规则／任务，最近对话负责局部语境，历史 locator 与精确 execution/result locator 负责按需恢复证据。

主记忆必须是非空、长度合格的纯文本，只允许一个完整的 text／markdown 代码块外壳；无效主记忆会使本轮明确失败。辅助草案必须是结构匹配、非空、长度合格的 JSON；允许一个完整的 Markdown JSON 代码块，去掉外层后仍严格校验字段、类型和尾随内容，不会从说明文字或多个代码块中猜取 JSON。无效辅助草案按 best-effort 丢弃。摘要失败会把本轮标记为 `context_failed`，原始消息仍在，可修复模型配置后 resume。没有足够空间且无法压缩完整历史时也会明确失败，不静默丢弃用户输入。原文可通过消息接口分页读取；有对应权限时，模型也可使用 `history_search` / `history_read` 核对原始消息。

个人记忆不是聊天模型自动写入的。网页设置或调用方显式调用记忆 API，用户可以审阅和删除；每位用户每个 workspace 最多 32 条，每条标题 128 字节、内容 512 字节。新会话默认 `memory_enabled=false`，开启后注入 enabled 的偏好。关闭开关只影响未来组装，已写入历史的内容不会被追溯移除。

## 当前工具目录与连接开关

每一步先由已挂载的 `ConversationToolHost.ConversationTools` 按当前权限生成目录，再校验工具版本、输入／输出 Schema、动作权限键、读写影响、超时、结果字节上限和幂等方式。目录按工具键排序并复制为独立快照；宿主后续修改注册缓冲区不会改写已保存的模型输入。

宿主可通过 `ConversationOptions.ToolAvailability` 绑定 SDK 的 `ConversationToolAvailability`。直接工具宿主、普通 Module 宿主或延迟装配的 `ConversationApplicationHost` 实现该可选接口时也会自动接入；显式选项优先。回调接受服务端的 runtime／workspace／user 身份及已注册工具键，工具未启用、连接断开／过期或状态未知时返回 `false`；不需要连接的本地工具返回 `true`。回调仅检查状态，凭证刷新与账号管理属于后续 F01。

检查覆盖新步骤目录、冻结步骤恢复、实际调用前以及业务／知识历史来源复核。目录及知识检索最多 30 秒，Identity／工具授权和连接检查最多 5 秒，具体工具继续采用定义自己的 timeout；这些期限还受 Agent 外部调用总上限约束。连接检查发生故障时返回统一 `tool_availability_failed`，内部错误文本不进入模型、历史或网页。目录变化不会替换冻结输入；连接恢复后可继续原步骤，已完成工具结果按原幂等记录复用。没有该可选策略的旧宿主继续自行通过目录和具体动作授权负责可用性；这不代表系统自动探测任意远端服务健康状况。

实现与实际 Identity／HTTP／浏览器证据见 [A03 工具目录验收](testing-2026-09-10-tool-catalog.md)。

## 产品接口

全部路径由 SDK typed Action/route 清单生成授权元数据，当前 Go 源码、公开客户端和契约测试共同约束实际接口。

| 方法 / 路径 | 行为 |
| --- | --- |
| `POST /agent/conversations` | 创建或按 client_id 重放 |
| `GET /agent/conversations` | 按最近更新时间排序；search、include_archived、before_id、limit |
| `GET /agent/conversations/{id}` | 详情，包含 active_run_id 和 revision |
| `PATCH /agent/conversations/{id}` | expected_revision + title / archived / memory_enabled；运行中拒绝修改 |
| `DELETE /agent/conversations/{id}?expected_revision=N` | 删除会话及子记录 |
| `POST /agent/conversations/{id}/messages` | 接受一条用户消息，返回 202 和 run |
| `GET /agent/conversations/{id}/messages` | 分页获取原始消息 |
| `GET /agent/conversations/{id}/runs/{runID}` | 查询运行状态及错误码 |
| `POST /agent/conversations/{id}/runs/{runID}/forks` | 从完成的稳定边界创建独立会话 |
| `GET /agent/conversations/{id}/runs/{runID}/trajectory` | 受控查看保存的请求、响应、上下文和工具轨迹 |
| `GET /agent/conversations/{id}/runs/{runID}/trajectory/export` | 下载确定性 JSON 轨迹及内容摘要 |
| `POST /agent/conversations/{id}/runs/{runID}/trajectory/replay` | 展示回放、录制模型夹具核对，或创建等待输入的独立分叉 |
| `POST /agent/conversations/{id}/runs/{runID}/trajectory/compare` | 按请求、响应和工具摘要对照另一条受权轨迹 |
| `GET /agent/conversations/{id}/runs/{runID}/events` | after_seq、limit 读取事件页 |
| `GET /agent/conversations/{id}/runs/{runID}/events/stream` | SSE 重放和跟随已提交事件 |
| `POST /agent/conversations/{id}/runs/{runID}/cancel` | 取消 |
| `POST /agent/conversations/{id}/runs/{runID}/resume` | 恢复最新失败/取消的 run |
| `POST /agent/conversations/{id}/runs/{runID}/respond` | 回答绑定的问题，或批准 / 拒绝具体操作 |
| `GET /agent/conversations/memories` | 个人偏好列表 |
| `PUT /agent/conversations/memories/{memoryID}` | 新建 expected_revision=0；修改使用现有 revision |
| `DELETE /agent/conversations/memories/{memoryID}?expected_revision=N` | 删除偏好 |

列表默认 50、最多 100。会话列表的 `next_cursor` 原样作为 `before_id`，不解析为会话 ID；并发更新期间属于实时列表，不提供快照分页保证。消息默认取最新一页并按序号升序返回，用 `next_before_seq` 继续向前翻。指定正数 `after_seq` 则从该序号之后按升序增量读取，用 `next_after_seq` 翻页，避免跳过中间消息。

SSE 的 `id` 是 run 内事件序号。断线携带 `Last-Event-ID` 或 `after_seq` 重连；连接最多 30 秒，每 250ms 读取一次新事件。事件包括 `run.queued`、`run.started`、`context.compacted`、`message.delta`、`run.completed`、`run.failed`、`run.cancelled`。终态事件里的 assistant_message_id 对应消息接口的完整回复。流只读，不重新触发模型；关闭浏览器不取消 run。

支持 `conversation.stream.v1` 的模型在生成过程中持续提交 `message.delta`，然后由 SSE 推送；这不是等待完整答案后切片。一个文本片段和 run 草稿在同一事务提交，成功后才继续读取模型。事件 data 示例：

```json
{"attempt":1,"offset":0,"text":"你好"}
```

`offset` 是当前 attempt 内的 UTF-8 字节偏移，不是 JavaScript 字符串长度。Run 快照包含 `draft_text`、`draft_bytes`、`last_event_seq` 和 `attempt`。刷新时用快照显示草稿，从其 last_event_seq 续订；相同或更旧事件序号去重，同一 attempt 的增量只在 offset 等于本地 UTF-8 字节数时追加，否则重新获取快照。`run.started` 的 `draft_reset=true` 表示新的 attempt 开始，清空旧草稿；resume 的 queued 事件也会标记草稿重置。run 的事件序号跨 attempt 继续递增。

只有模型明确正常结束、最终文本与草稿一致，才原子写入正式 assistant 消息并清空 run 草稿。失败或取消的草稿保留供查看，永远不注入后续上下文。resume 或租约恢复重新生成整条回复，清空上一 attempt 的草稿；不宣称能从模型中断的 token 继续生成。收到 completed 后从消息接口读取正式回复。客户端自行区分旧失败草稿与新的正式回答。

发送示例：

```json
{"client_message_id":"browser-generated-uuid","message":"继续刚才的讨论"}
```

刷新网页：先取会话详情及消息；如果 active_run_id 非空，查询该 run 并续订事件。发送失败重试时保留原 client_message_id，不生成新键。

## 模型配置与联调

SaaS 可只启动 Conversation，无需设置旧的 `AGENT_HTTP_*`。后者仍只用于 Interactive / Task；只要设置了任何旧 Provider 参数，就必须完整配置且通过校验。

模型网关示例（密钥在本地环境或部署密钥管理中配置）：

```sh
export AGENT_CONVERSATION_PROVIDER='gateway'
export AGENT_CONVERSATION_BASE_URL='https://models.example.com' # 替换为实际模型服务地址
export AGENT_CONVERSATION_PROTOCOL='chat_completions'
export AGENT_CONVERSATION_MODEL='glm-5.3-flash-free'
# 配置 AGENT_PROVIDER_API_KEY；也可以使用 AGENT_CONVERSATION_MODEL_API_KEY，后者优先。
# 配置 AGENT_SAAS_API_KEY，作为 Runtime 访问 Agent 的 service key。
export AGENT_SAAS_RUNTIME_ID='your-runtime-id'
export AGENT_SAAS_DB_DRIVER='sqlite'
export AGENT_SAAS_DB_DSN='agent.db'
export AGENT_SAAS_ADDRESS=':8090'
# 绑定现有 Identity 应用；不把用户登录令牌用作应用服务凭证。
export IDENTITY_ENDPOINT='https://identity.example.com'
export IDENTITY_WORKSPACE_ID='your-workspace-id'
export IDENTITY_AUDIENCE='your-identity-application-key'
export IDENTITY_ISSUER='https://identity.example.com'
# 配置 IDENTITY_SERVICE_ACCESS_TOKEN；客户端会校验 Identity Descriptor 的协议、issuer 与 audience。
# 租户与工作区不同的部署还需配置 IDENTITY_TENANT_ID。
go run ./cmd/domainry-agent
```

这些 Identity 参数复用 Identity SDK 的环境配置；应用需在 Identity 中登记，服务凭证必须绑定到同一租户／工作区／应用。`IDENTITY_AUDIENCE` 是应用标识，不从模型或请求参数推断。Identity SDK 通过服务端 Descriptor 校验协议、issuer、audience 和部署模式，不再要求部署者维护通用 capability 摘要。应用服务凭证由 SDK Transport 持有，Agent 运行记录只保存稳定主体标识与角色。初始绑定最多 15 秒，配置缺失、服务不可用或 Descriptor 不兼容会阻止会话服务启动；运行期间主体解析失败会停止本次执行，恢复必须重新通过当前授权。

根据已接入服务的接口约定，支持以下协议。服务地址通过部署配置传入，不绑定具体服务商。模型必须出现在所选协议的目录中且属于 API key 的 scope；目录可变，因此不硬编码模型名称或按前缀猜协议。

| AGENT_CONVERSATION_PROTOCOL | 相对路径（拼接配置的服务地址） | 输出 token 参数 | 目录示例（非完整列表） |
| --- | --- | --- | --- |
| `chat_completions`（默认） | `/v1/chat/completions` | `max_completion_tokens` | `glm-5.3-flash-free`、DeepSeek、Kimi |
| `messages` | `/v1/messages` | `max_tokens` | Claude、Gemini、MiniMax |
| `responses` | `/v1/responses` | `max_output_tokens` | `gpt-5.6-sol`、`gpt-5.6-terra`、`gpt-5.6-luna` |

`gateway` 模式使用 `x-api-key`，Chat 使用 `max_completion_tokens`；`AGENT_CONVERSATION_BASE_URL` 配置服务源地址并按所选协议拼接路径。`AGENT_CONVERSATION_MODEL_URL` 可覆盖完整端点。Messages 把前置系统消息合并到顶层 system；Responses 每次传完整 input，并设置 store=false，不传 previous_response_id 或 Provider conversation。纯文本及摘要路径不传工具；工具路径按对应协议传定义、调用和结果。签名 / 加密推理续接块只存内部步骤，浏览器只收到文本及明确的工具视图。

通用兼容端点可设置 `AGENT_CONVERSATION_PROVIDER=compatible`（默认），此时必须提供 MODEL_URL 或 CONVERSATION_BASE_URL。Chat/Responses 使用 Bearer，Messages 使用 x-api-key 与 anthropic-version。兼容 Chat 使用 max_tokens，gateway Chat 使用 max_completion_tokens。已有仅实现 `GenerateConversation` 的注入模型仍可使用，但不公布 stream 能力。

回复请求使用 stream=true；压缩摘要使用 stream=false。聊天流要求正常 stop 和 `[DONE]`，Messages 要求 end_turn 和 message_stop，Responses 要求 response.completed、completed 状态及最终文本匹配。遇到工具调用、截断、异常 EOF、格式错误、空回复或超限会失败，不自动发第二次请求重试。SSE 事件参考 [OpenAI Responses](https://developers.openai.com/api/reference/resources/responses/streaming-events) 和 [Anthropic Messages](https://platform.claude.com/docs/en/build-with-claude/streaming)。

Provider 默认输出 4096 tokens、HTTP 总超时 120 秒；Agent 外部调用安全上限默认 2 分钟且不超过 run 的 5 分钟总期限，较小的工具、授权、知识或 Connector owner 超时继续优先。可通过 `ConversationOptions.ExternalCallTimeout` 或 `AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT` 缩短，最大 5 分钟；run 总期限对应 `RunTimeout`／`AGENT_CONVERSATION_RUN_TIMEOUT`。应用层回复最多 8 KiB、摘要最多 4 KiB、单条用户消息最多 16 KiB。模型窗口需容纳输入预算、输出及协议开销，字节预算与 token 上限独立。取消本地 run 会关闭模型 HTTP 请求；其他 Agent 实例收到取消后最迟在续租失败时关闭请求。读取工具超时保存 `tool_timeout`；写工具已经发出后超时保存 `external_result_unknown` 并要求核查，不作为确定失败重放。不能保证上游停止计费，已接入服务的文档未承诺请求幂等或独立取消端点。

Module 通过 `module.Options.ConversationProviderName`、`ConversationProtocol` 选择协议，或通过 `ConversationProvider` 注入无状态模型；`module.ConversationOptions` 调整预算和 worker 参数。环境配置由 `module.OptionsFromEnvironment()` 统一加载。

未配置模型时仍可管理会话和记忆，发送返回 503 `model_not_configured`，SaaS `/readyz` 也返回 503。配置错误（如 gateway 缺地址 / key / model）会阻止启动。readiness 检查配置、worker 生命周期及会话表可读性，不发付费模型请求，不代表上游实时健康。SaaS Descriptor 仅公布已挂载能力；Conversation-only 的 remote Binding 不启动业务 worker、不挂载业务 Adapter。静态 capability catalog 仍描述源码支持的契约，并与 Runtime 做摘要校验。

本次 SDK 与 Agent 同时修改。当前 `go.work` 引用当前仓库与相邻的 `../domainry-agent-sdk`、`../domainry-connectors` 和 `../domainry-identity`，用于本地编译联调；没有添加 go.mod replace。发布消费前需先发布新的 SDK 标签、更新 Agent 的 SDK 依赖，再发布 Agent 并升级宿主依赖；相关源码依赖的新版本仍待发布。

验证覆盖 SQLite 持久化重开（包括草稿）、并发幂等、跨身份隔离、取消和租约 fencing、输入冻结、摘要失败恢复、原文保留、Conversation 独立启动和 readiness、三种协议的模拟 HTTP 联调、首段早于完成、Module/SaaS 到浏览器 SSE、断线重连、取消上游请求与 UTF-8 字节偏移。PostgreSQL/MySQL 的迁移通过 ORM 方言检查；尚未连接真实 PostgreSQL/MySQL；外部模型真实验收范围见下文。

真实模型验收需先配置网关地址及 API key，再显式执行以下命令（会发送三次模型请求，可能消耗额度；日常 go test 默认跳过）：

```sh
AGENT_CONVERSATION_LIVE=1 go test ./internal/infrastructure/provider -run '^TestGatewayLiveConversation$' -count=1 -v
```

该测试验证真实首段回调、带历史的第二轮回复、结构化摘要；不会输出 key 或原始模型响应。它不替代数据库和浏览器链路测试。2026-09-09 已使用临时注入的 key，通过 glm-5.3-flash-free 的 Chat Completions 真实验收：流式回复、带历史的第二轮回复、结构化摘要，共三次请求。Messages 和 Responses 仍仅完成模拟协议验收。详见 [测试记录](testing-2026-09-09.md)。

## 日常会话体验补齐（2026-09-09）

- 浏览器输入草稿按本地测试身份范围和 conversation ID 写入 localStorage；切换、刷新后恢复，发送被服务端接受后仅清理该条草稿，删除会话成功后清理其本地草稿。尚未发送的内容不进入服务端消息历史。
- 发送结果不确定时保留同一逻辑发送的 client_message_id，刷新后重试同样文本继续使用该标识。迟到的确认不会清除另一标签页中更新的草稿。浏览器存储被禁用或容量不足时退回当前页面内存，并明确提示无法跨刷新恢复。
- 当前草稿 namespace 为 local-playground，适配固定本地测试身份。未来正式用户入口须注入实际用户/工作区范围，不能把本地测试范围用于多用户入口。
- 前端接入现有标题 search 查询、分页和归档过滤，搜索不更改正在查看的会话。个人记忆支持编辑并保留启用状态；可从完整消息打开预填表单，经用户确认保存。超过 512 字节时要求提炼，不自动截断。
- 模型 HTTP 401/403、402、429、408/504、其他 5xx 分别转成访问拒绝、额度/账单限制、限流、超时和服务不可用的稳定错误码；网络异常单独分类。不保存上游错误正文、URL 或凭证。429 不等同于余额不足。
- Run 持久化使用白名单保留安全错误类别，未知错误继续使用 provider_failed/context_failed。浏览器将错误码翻译成中文处理建议；生成中断的草稿仍保留。流式连接恢复后清除该连接的临时错误提示。

真实长会话验收使用默认 65,536 字节预算和独立 SQLite 数据库，覆盖多次自动摘要替换、用户纠正、未完成事项、完整原文分页及服务实例与数据库重开，见测试记录。该测试通过 `AGENT_CONVERSATION_LONG_LIVE=1 go test ./integration -run '^TestGatewayLiveLongConversation$' -count=1 -timeout 10m -v` 显式开启，会调用真实模型；日常测试默认跳过。


## 对话中的个人记忆操作

`memory_search` 查询个人记忆；`memory_save` 新增、更新或启停；`memory_forget` 删除。
只有已授予相应 Identity 权限且宿主装配本地原子执行存储时，写工具才会进入模型目录。
模型只能选择工具与参数，不能提交授权或 worker 凭据。

消息发送可携带如下字段，明确允许本次请求管理当前用户自己的个人记忆：

```json
{
  "client_message_id": "request-unique-id",
  "message": "记住：周报按项目组织",
  "write_scope": { "personal_memory": true }
}
```

默认没有这项范围。未提供范围时，具体记忆操作暂停并展示确认；提供时直接执行范围内的操作，
仍逐次检查 Identity 权限和期望修订号。同一 client_message_id 的重试必须保持原消息与原范围；
范围随本次 Run 冻结，不能通过恢复接口修改，不会继承到下一条消息。
网页开关与“使用个人记忆”不同：前者授予本次修改范围，后者决定是否把已启用记忆纳入上下文。

本地变更与工具结果、执行事件同事务提交。记忆内容与原始对话分别保存；删除记忆不会删除曾经
包含这些内容的历史消息。具体版本、来源记录保留与用户数据清理仍按能力清单继续完善。

## 个人待办

`todo_create` 一次创建 1–20 项并返回同一批次的稳定序号；`todo_list` 查询，`todo_get` 读取完整事项；
`todo_update` 修改或将状态设为 `completed` / `open`；`todo_delete` 删除。完成或删除前一项后，
原来的第二项仍是 `position=2`。多个批次存在歧义时通过 `ask_user` 等待真实用户选择。

消息可传 `"write_scope":{"personal_todos":true}`，允许本次请求管理当前用户自己的待办；
未提供时具体写入等待确认。它与 `personal_memory` 分别保存，彼此不能代替，也不能增加 Identity 权限。
网页编辑调用下列同一存储能力的接口，直接操作仍检查对应工具权限，不依赖已配置模型：

| 接口 | 参数与行为 |
| --- | --- |
| `GET /agent/todos` | 可选 query、status、source_conversation_id、batch_id、cursor、limit；查询当前用户的事项 |
| `GET /agent/todos/{todoID}` | 返回完整说明、截止日期、来源与修订号 |
| `POST /agent/todos` | client_id、items，可选 source_conversation_id；批量校验并原子创建 |
| `PATCH /agent/todos/{todoID}` | client_id、expected_revision、patch；修改指定字段，冲突返回 409 |
| `DELETE /agent/todos/{todoID}` | JSON 正文携带 client_id、expected_revision；重复原请求返回原回执 |

创建项必填 title、timezone，允许 description，以及 due_date / due_at 之一。title 最多 128 UTF-8 字节，
description 最多 1024 字节；每个所有者最多 1000 项。due_date 是 IANA 时区内的 `YYYY-MM-DD` 日历日期，
不隐含零点；due_at 是明确 RFC3339 时间，偏移必须匹配该时区。修改其中一个截止字段会清除另一个，
空字符串用于取消截止日期；只改标题时保留原来的精确时间。

列表按批次创建时间倒序、原始项次正序返回，默认每页 20 项。扫描和响应体均有界；complete=false 时
继续使用 next_cursor，不能把第一页作为全量结果。游标绑定身份与查询；并发修改可能需要刷新。
调用方重试时必须保留原 client_id、参数和修订号，同键改参数返回冲突。网页保存不确定请求，刷新后
可继续核查同一次操作；删除来源会话后，旧创建请求也不会重复创建事项。

真实 Identity、HTTP、SQLite 及模型协议夹具的测试覆盖上述流程；新的记忆 / 待办界面仍待浏览器验收，
实际外部模型的指代理解另行验证。详见 [个人待办验收记录](testing-2026-09-10-tools.md)。

## 工具结果压缩与原始结果读取

在宿主开放并授权 `tool_result_read`、且挂载结果存储接口时，执行器会将较大工具结果转换为
`stored_result_preview`，再冻结下一步输入。完整数据仍在已有工具调用账本，不增加独立结果表。
预览保留实际 status、resource_id、error_code、原结果字节数、引用和真实 JSON 前缀，明确
`content_complete=false`。原始用户消息与答复、assistant 文本、调用参数和 Provider 原生续接块均不改动，
工具调用与结果保持配对。预览不能作为全量统计依据，模型需要读取遗漏的相关内容。

每个结果引用包含 conversation_id、run_id、step、call_id 和完整结果的 SHA-256。读取工具接受引用、
offset 和 max_bytes，返回原始结果 JSON 的 UTF-8 分片、next_offset、total_bytes 和 complete。
max_bytes 默认 4096，上限 8192；遇到大量转义内容或较小上下文预算时，实际分片可以更小。
按 next_offset 连续读取，从 0 开始拼接全部 json_text 后才能重建完整 JSON。最近一步明确请求的
读取结果会保留，避免刚读取的分片再次变成只能读取的预览。

每次读取都验证来源所有者、不可变结果校验值、原工具版本和当前权限；模型下一次请求前再次授权。
即使引用的是另一个已完成会话中的结果，也适用同样规则；对结果读取操作的再次引用会追溯原来源授权，
不能通过多层引用保留已经撤销的数据访问。删除来源会话后，原引用无法继续读取。

默认先将结果预览限制为 8192 字节以内（较小上下文取其四分之一），仍超总预算时进一步缩小旧结果预览。
预算按完整 JSON 包括转义、工具定义、模型配置和步骤包装计算；历史摘要提前为这些内容预留空间。
压缩后的输入及 `context.tools_compacted` 事件同事务保存，事件只包含步骤和字节统计；重启复用相同输入。
这些应用侧元数据不会作为额外的 Provider 协议字段传出。

如果没有结果读取权限、没有存储支持，或保留的用户输入、调用参数和续接数据仍超出预算，则明确失败，
保留已完成操作及完整结果。运行内压缩与跨轮定位已有代码，浏览器和实际模型验收仍待完成；
不能仅以夹具测试视为整批 A07 已交付。验证范围见 [工具阶段记录](testing-2026-09-10-tools.md)。

## 跨轮执行定位与历史运行查看

`history_search` 和 `history_read` 返回原消息的 `run_id`。在宿主开放 `execution_read` 时，
回复上下文增加最多四个最近运行的定位信息，从最近 32 条原始消息中去重取得；仅包含会话、运行、消息 ID 和序号。
这些信息随逐轮输入冻结，独立于模型生成的摘要。摘要旁还保留来源会话与 `summarized_through_seq`，
较早工作通过原始历史搜索恢复定位。资源 ID 和执行结果不会通过这个自动索引预先注入。

`execution_read` 接受实际取得的 `conversation_id` / `run_id`，从原有工具账本分页读取已开始的调用，
默认每页三项，最多五项。返回历史观察到的调用状态、结果状态、资源 ID、错误码；已经完成落库的结果提供
`tool_result_read` 所需的完整引用。尚未执行的模型提议不在账本目录内；`complete=true` 只表示当前分页结束，
不表示请求中的所有工作已经完成，更不表示外部业务资源现在仍处于记录中的状态。

每项调用都检查原工具定义及当前资源权限，再返回任何工具名、状态或资源 ID。不能披露的项省略并标记
`omitted=true`，不能将空目录解释为从未执行过操作。游标绑定所有者、会话、运行、查询规格和事件序号；
运行变化时返回 `execution_cursor_changed`，需重新读取第一页。目录不包含工具原始参数、完整正文、授权证据或
Provider 续接状态；原始结果通过单独读取获取。读取当前正在执行这一调用的 Run 被拒绝，避免自引用。

目录结果保存原调用与观察结果的校验值。目录或完整结果被再次读取、压缩、在下一步模型请求中使用时，
沿来源关系再次授权；嵌套读取不能代替原工具权限。恢复冻结步骤时仍执行这些检查；结果已变化则要求重新读取。
遍历去重并限制最多 256 个记录，防止循环或无限展开。目录读取只读账本，不重新执行、确认或恢复原业务操作。
此功能使用可选的 SDK 存储接口，不新增数据库表；旧账本记录无需补写即可查询。

新完成的工具结果引用与 `tool.completed` 事件、Run 公开快照同事务保存。网页每条消息提供“查看处理记录”，
通过原有 owner-scoped Run 接口加载对应运行，独立订阅非终态运行的 SSE，展示结果节选、等待状态和已保存的回复。
查看窗口不会替换主对话观察的 Run；关闭窗口、切换会话或登录身份会取消相应请求及订阅。
旧版没有结果引用字段的 Run 仍能展示原记录，模型可以通过账本查询取得引用。

## 公共执行规则与旧 Task 的边界

`internal/execution` 只包含无身份、无存储依赖的预算与 JSON 校验规则：

- `Budget.Reserve` 返回预留后的调用数与逻辑成本，拒绝负数和整数溢出，不直接修改运行状态。
  Task 在原有带 fencing 的数据库事务中预留；Interactive 从持久记录检查；Conversation 在遍历已冻结步骤时重建使用量，
  恢复已有步骤不会额外增加逻辑调用。默认调用上限共用 20，具体上限仍取对应运行 / 服务配置。
- Task 的逻辑成本继续使用已有工具权重及 low / normal / high 配置。Conversation 目前只计算调用次数，成本 charge 为 0；
  这些单位不代表模型 token 或实际账单金额。
- JSON Schema 编译与校验由 Task 输出和 Conversation 工具共用。Task 输出从只检查必填字段升级为完整契约校验，
  包括嵌套对象 / 数组、类型、枚举、范围、额外字段和声明的格式；保留原有输出字节上限。
  执行时不获取远程 Schema，引用必须可在提交的 Schema 内解析。

Task 的启动与工具回调通过同一个 `authorizeTaskRun` 调用宿主，检查当前主体、工作区及 Task key / version。
每次回调再检查当前允许的工具列表，通过后才预留预算；取消请求存在时拒绝新调用。
执行请求、账本及审批草稿使用本次授权结果；Task 宿主仍检查原工具凭证、具体记录与字段权限。
Conversation 继续使用独立 `ConversationToolHost`，实际授权范围和确认绑定沿用其原有规则，
不需要 ProcessID、NodeInstanceID 或 TaskDefinition。两类状态机、等待确认与恢复语义没有合并。

Module 的两阶段装配提供可选 `modulehost.ConversationApplicationHostBinder.BindConversationHost`：
持久层宿主先通过 `DeferredConversationHost` 声明延迟启动，待当前授权服务就绪后，单独绑定
`ConversationApplicationHost` 的授权器与可选业务源。绑定之前不发布会话服务 / HTTP Adapter，
也不领取已排队的会话。这个入口不要求实现旧 Interactive、Task、Proposal、Audit、Analysis 接口；
独立网页宿主 `internal/assembly/web/host.go` 已使用这个入口装配 Identity 与 Agent。

延迟装配的默认授权器、个人工具宿主及工具状态从后绑定的会话宿主解析，不提前捕获持久层宿主的同名能力；
显式 `ConversationOptions` 配置仍优先。缺少授权器、未声明延迟启动、重复绑定或关闭后绑定均报错，
不替换运行中的服务。必须在读取服务 / Descriptor / Adapter 或开始服务 HTTP 前完成绑定。
已有完整 Runtime 宿主仍可用 `BindApplicationHost` 一次装配；在会话已独立绑定后补绑旧接口，也保留原会话实例。

Module 工具接口与 SaaS 仓储 RPC 均保留预算错误 `agent.task.tool_call_limit` / `agent.task.cost_budget_exceeded`，
HTTP 状态为 429。执行预算不能靠重试原调用补充，因此错误的 `Retryable` 为 false。
新的仓储错误响应携带 code、class 和 retryable；Remote 验证 class 与 HTTP 状态一致后恢复 SDK 错误，
旧响应继续走兼容路径。未知数据库错误使用通用错误码，数据库及宿主的原始错误文字不进入仓储响应。
