# Responses SSE 交付前重试

这是 Ricky-Hao/new-api 的本地补丁。兼容上游可能返回 HTTP 200，在初始化后以 `response.failed` 和 EOF 结束。原网关此时已经发出响应 ID，并按失败终态结算。此组依赖 [`responses-failure-logs`](../responses-failure-logs/README.md) 的逐次诊断、事件状态提取和脱敏记录，使用原控制器的选渠、次数预算和 `DecideRelayRetry`。固定来源和顺序见根清单。

## 启停和代价

在网关进程环境中设置 `RESPONSES_SSE_RETRY_UNKNOWN=true` 并重启实例。还须允许自动重试状态 500 且有剩余重试次数。设为 `false` 或移除后重启，恢复默认关闭。此开关只控制无法归类且无明确错误状态的 `response.failed`。有明确状态或可辨认错误类别的安全失败始终查原策略。将 `RetryTimes` 设为 0 会关闭全局重试，也影响其他接口。

每次尝试重新选渠，可能仍选到原渠道，可能重复调用并产生上游费用。单组 `RetryTimes=3` 最多共 4 次请求。若每次 60 秒才失败，整次请求可能约 4 分钟或更久。检查客户端、反向代理及网关超时，保持原有心跳设置。心跳只能维持连接，无法延长客户端总时限。上游没有报告用量或工具执行不保证上游免费或未执行。对可能产生外部副作用的请求需评估重复执行风险。

## 交付边界

- 仅限原生 `POST /v1/responses` HTTP 200 SSE 处理路径。直接非 200、非流、协议转换、WebSocket 与没有数据事件的空流沿用原逻辑。已交付业务事件、客户端取消、心跳或写入失败、严格会话、固定单次渠道或预算耗尽均不能重放。
- 仅暂存安全的 `response.created`、`response.queued`、`response.in_progress`、下列纯保活通知和单个候选失败。合计至多 8 帧、64 KiB，从扫描到首个数据帧起至多 30 秒。遇到首个其他事件、超限或无法判断时，按序放行并关闭本次重试窗口。等待上游首帧的时间另计。`frt` 记录最终尝试的首个上游数据帧相对整个请求开始的时间，不代表客户端可见输出时间。
- 仅在 EOF 或 `[DONE]` 干净结束后考虑重放。识别 `response.failed`、`response.error`、`error` 及明确标为 `failed` 的 `response.done` / `response.completed`。无失败事件的 EOF、`incomplete`、取消、解析异常、冲突状态、多终态或携带专用轮次或推理响应头的流均不重放。非空输出项、推理、图像、工具执行、非零用量和未知扩展字段都按不安全处理。
- 直接检查原始字段，排除参数、上下文、内容政策等可辨认的业务错误和系统排除码。明确的事件 HTTP 错误状态优先。无状态时，服务端内部错误参考 500，过载或不可用参考 503，网关错误参考 502，限流参考 429，超时参考 408 或 504。504、524 等系统排除仍生效。分类是保守判断，供应商自定义描述可能导致漏判。确认具体错误语义后再调整分类。
- 复用一次预扣。舍弃的帧不进入回复插件和用量累加器。最终流按原协议交付一次，沿用原结算或退款规则。按量计费无输出、无用量的失败可为零，固定请求费及实际产生的工具费仍按原定价结算。后续选渠或 HTTP 请求若直接失败，沿用原错误处理。

## 前置保活通知

[OpenAI Python SDK 的流事件集合](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response_stream_event.py)未列出通用 JSON 心跳。下表列出兼容的 `data:` 对象及依据。示例均为本地合成数据。

| 完整对象示例 | 固定版本的实现依据 |
| --- | --- |
| `{"type":"keepalive"}` | 服务日志中曾有 `sequence_missing` 拦截。旧日志无法确认有无其他字段。仅接纳只有 `type` 的对象。 |
| `{"type":"keepalive","sequence_number":3}` | [ccLoad 的 isHeartbeatEventType](https://github.com/caidaoli/ccLoad/blob/69486b24da8316db6b1891c40dc47797b71a0f53/internal/app/proxy_sse_parser.go)、[hypitoken 的 keepalive 注释](https://github.com/hypit-ai/hypitoken/blob/251608a3c924e16ee57c76960c4bdb5befacb8dd/internal/server/codex_oauth_proxy.go)、[CLIProxyAPI 的 keepalivePayload](https://github.com/router-for-me/CLIProxyAPI/blob/ece3f52a4146f2bdf49e28d2d65572668a3f897e/internal/runtime/executor/xai_executor_execute.go) |
| `{"type":"ping"}` | [Floway 的 PING_KEEP_ALIVE_FRAME](https://github.com/Menci/Floway/blob/4d9aaa6aa20e88b598541e3adfb7fba5ae8eba69/gateway/data-plane/src/pipelines/chat/openai-responses/stages/encode-protocol-response.ts) |
| `{"type":"response.heartbeat"}` | [opencodex 的 heartbeatFrame](https://github.com/lidge-jun/opencodex/blob/0a8d98933ff5da5621385cee22d6cb01827678c5/src/bridge/sse.ts) |
| `{"type":"response.ping"}` | [grok 的 responsesKeepaliveFrame](https://github.com/Shen-An/grok/blob/a75801753d0398620ba67a74dfb53d69a1f7f53d/internal/server/server.go) |

只有 `keepalive` 可选带 `sequence_number`。提供时，取值须为 DTO 的 `int` 可表示的非负十进制整数，拒绝负号、小数、指数、字符串和 `null`。无序号时，四种保活都只能有 `type`。仅保活后 EOF 不触发重试。`response.failed` 缺少 `response.status` 时仍须有可解析的 `response.error` 对象，并通过其余检查。按原始 JSON 校验层级、大小写、键集和 DTO 一致性。额外键即使为 `null` 也会拦截。前缀对象存在重复键（含转义后同名）或嵌套超过 64 层时停止暂存。扫描器仍略过冒号注释与 `event:` 等元数据，不能用它们补全 `data:` 中的类型。

每条暂存的保活立即发一个 `: PING` 注释，和定时心跳串行写入。原 JSON 同其他帧一起计入窗口，重复通知不续期。留用时按原顺序交付一次，舍弃时只有传输注释可能已发出。写入或刷新失败、失败后再来通知都不能重试。只识别 JSON 数据事件的客户端可能在暂存期间仍超时。传输注释也可能已提交下游 HTTP 200，后续错误须结合流终态判断。

启用匹配的回复插件时，原生 Responses 重试路径上的独立 `: PING` 注释仍经报告采集层写出。回复检查器只在没有未拼完的事件、单次写入恰好是这条完整注释时直接返回底层写入结果。即使后续刷新没有报错、请求尚未取消，写失败也会阻止重试。业务帧继续经过回复检查。`TestResponsesSSERetryReplyPing` 用本地故障写入器验证调用次数、策略和结算，并检查正常重试后只交付已遮盖的最终回复。

## 图像与缓存配置的兼容范围

以 openai/openai-python 固定提交 `59acf71bc9c45061d41ca8b929d7c36368ed77a9` 为据，[创建事件](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response_created_event.py)和[失败事件](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response_failed_event.py)的 `response` 都是 [Response](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response.py)。`prompt_cache_options` 表示已应用的配置。当前 `relaykit/dto/openai_response.go` 的响应结构不保留该字段，原先检查原始帧时会把它当作未知扩展，导致初始化帧或失败帧提前放行。

同一 `Response` 定义中的 `image` 描述图像上下文优化策略。仅在 `response.image` 接受只含 `context_compression` 的对象，值须为 `enabled` 或 `disabled`。缺省可以，显式 `null` 无法确认配置，仍拦截。该配置不表示生成图片，也不会放行图像事件或非空 `output`。

仅在 `response.prompt_cache_options` 接受缓存配置。可缺省或为 `null`。对象须有 `mode`（`implicit` 或 `explicit`）和 `ttl`（`30m` 或 `12h`），只可另带字符串或 `null` 的 `comparison_response_id`。错层、缺项、类型或枚举不符、额外键均不能据此重放。其余校验和策略照常执行。单独的 `tool_usage` 对象记录托管工具用量，可能遗漏调用，即使计数为零也拦截。

## 排查一次失败

1. 用请求 ID 查服务日志 `responses_failure`，按 `attempt` 和 `channel_id` 关联同一次尝试。有消费行时，对照 `other.admin_info.responses_failures`，其中保留此前最多 32 次重放和当前尝试的脱敏诊断。`http_status` 保留实际 HTTP 状态，`event_status` 只取事件明确提供的错误状态。`reason` 描述失败分类。
2. 若有 `retry_block_reason`，该尝试在正式策略前已失去资格。它记录首次拦截，可早于失败帧。同一尝试内多个不同失败共用此码，重复事件仍去重。SSE 在扫描、心跳和暂存检查结束后才写失败 WARN，和决策日志的先后顺序可能变化。没有观察到协议失败时不增加此诊断。WebSocket 的记录时机不变。
3. 已进入正式决策的尝试省略 `retry_block_reason`。查 `responses_sse_retry` 和 `admin_info.request_policy` 的 `action`、`reason`，包括严格会话、固定单次渠道、剩余预算耗尽和策略排除。`policy_basis` 为 `event_status`、`error_category`、`unknown_fallback` 或 `unknown_disabled`。`policy_status` 仅供策略查询，未查时服务日志为 0，管理员记录省略。流内推断不会触发渠道禁用。真正舍弃前缀并重试后，再查 `responses_sse_result` 的 `attempts` 和 `success`。

| 首次拦截位置 | `retry_block_reason` |
| --- | --- |
| 控制器未初始化、HTTP 条件、全局次数为零 | `not_initialized`、`http_status`、`retry_disabled` |
| 存在 `X-Codex-Turn-State` 或 `X-Reasoning-Included`，包括空值或多值头 | `turn_state_header`、`reasoning_header` |
| 暂存帧数、字节数、首帧后暂存超时 | `frame_limit`、`byte_limit`、`prefix_timeout` |
| 数据对象缺 `type`、空字符串、类型非法或与 DTO 冲突 | `missing_event_type`、`empty_event_type`、`invalid_event_type` |
| 已知保活形状不符、未识别事件 | `invalid_keepalive`、`unknown_event` |
| 输出、推理、图像、工具事件或其他终态 | `output_event`、`reasoning_event`、`image_event`、`tool_event`、`other_terminal` |
| 响应归属、结构或状态异常 | `response_id_mismatch`、`missing_response`、`invalid_response`、`invalid_response_status`、`initial_status`、`terminal_status`、`incomplete_details`、`background` |
| 失败后又有事件或终态 | `after_failure`、`multiple_terminals` |
| 输出、推理或文本配置、工具和用量风险 | `response_output`、`invalid_text_or_reasoning`、`tool_usage`、`unsafe_usage` |
| 图像或缓存配置不符、设置错层、未知事件或错误字段 | `invalid_image_config`、`invalid_cache_options`、`misplaced_setting`、`unknown_event_field`、`unknown_error_field` |
| `access_programs` 的有效访问计划、`input_transformations` 中被移除的推理输入 | `access_policy`、`reasoning_transformations` |
| `moderation` 的输入输出审核结果、`prompt_cache_diagnostics` 中可能包含的缓存未命中 Token 估算 | `moderation_result`、`cache_diagnostics` |
| 其余未识别的响应字段，按值形状拦截 | `unknown_response_object`、`unknown_response_array`、`unknown_response_scalar`、`unknown_response_null` |
| 错误结构、错误码、业务排除或冲突 | `unexpected_error_field`、`invalid_error`、`error_param`、`invalid_error_status`、`excluded_code`、`business_error`、`status_conflict`、`category_conflict` |
| 非法 SSE 行、事件解码或原始对象解析失败 | `malformed_sse`、`invalid_json`、`invalid_envelope` |
| 取消、心跳、流错误或非正常结束 | `client_cancelled`、`ping_failed`、`stream_error`、`scanner_error`、`stream_timeout`、`abnormal_end` |
| 末端失败数量、输出、状态复核、类别排除或不适用未知兜底 | `failure_count`、`observed_output`、`status_mismatch`、`excluded_category`、`unclassified_event` |

只有选渠和 `stop/stream_not_successful` 时，先查同次失败的拦截码。同一帧有多个扩展时按键排序检查，只记录固定类别。旧版 `other_event`、`unknown_response_field` 可能来自更早的创建帧或通知，不能反推具体事件、字段或新码。`has_output=false` 只描述已识别的输出，无法排除工具、用量和未知字段风险。单凭 HTTP 200、EOF、耗时、字节数、零用量或缺少事件状态，无法还原上游帧、认定上游 HTTP 500 或授权重试。原始输入、输出、消息、头值和未知键名均不写入新增诊断。普通用户和令牌日志不含管理员字段，无需开启原始帧调试。

### 保活拒绝条件与失败终态

仅当本次尝试的首次拦截为 `retry_block_reason=invalid_keepalive` 时，`responses_failure` WARN 和管理员 `responses_failures` 才附带以下两个字段。`keepalive_type` 只取 `keepalive`、`ping`、`response.ping`、`response.heartbeat`。`keepalive_issue` 记录首个命中的条件。同次尝试的不同失败共用这两个字段，后续通知不会覆盖它们。没有协议失败就不写这类诊断。

| `keepalive_issue` | 判定依据 |
| --- | --- |
| `decode_failed` | 能从原始对象确认保活类型，但流事件 DTO 解码失败。小数、指数、字符串或溢出序号也可能在此失败，不能据此确定出错字段。 |
| `response_payload` | 通知中解码出了 `response` 对象，包括空对象。 |
| `sequence_null` | `keepalive` 的序号显式为 `null`。旧版的 `sequence_missing` 只说明当时缺序号，带额外字段的无序号通知现记为 `extra_field`。 |
| `sequence_invalid`、`sequence_mismatch` | `keepalive` 的原始序号或 DTO 序号非法，或两者数值不一致。负号（含 `-0`）不合法。 |
| `unexpected_sequence` | 另外三种通知出现序号（含 `null`），或 DTO 带有序号。 |
| `extra_field` | 通过前述检查后仍有多余字段，包括值为 `null` 的字段。 |

只有 SSE `response.failed` 记录 `failed_response_status`。按该事件解码结果，`no_response` 表示没有响应对象（缺省或 `null`），`missing` 表示有对象但缺 `status`，`failed` 表示明确给出字符串 `failed`，`other` 包括显式 `null`、空字符串、其他值或类型。该分类不使用顶层状态、HTTP 状态或网关推断值。旧记录没有此字段时无法补判。新增字段只发固定分类，不含序号、额外键名或任何未知值，不影响重试资格和流的交付。

先按 `attempt` 看每次失败，再对照最终尝试的 `stream_status.response_status`、`end_reason` 和策略结果。对实际交付的 `response.failed`，网关按失败处理。若 `failed_response_status=missing`，宿主可能把同一合成流显示为 `completed`。若 `server_error` 后重试成功，前次失败仍保留，最终尝试可以是 `completed`。单条 WARN、HTTP 200 或 `eof` 都不能说明整次请求的结果。历史流的真实形状无法从旧拦截码推断。上线后等自然复现，再按请求和尝试关联宿主结果。

## 验证与退役

从维护根运行 `GOWORK=off GOFLAGS=-timeout=20m python3 tools/patchset.py test --target .work/application`。契约使用本地模拟上游、临时 SQLite 和内存 Redis，覆盖保活、前缀期限、配置、首个拦截原因、尝试归属、恢复、停止、耗尽、交付顺序、结算、退款和日志隔离，并运行旧组回归。合成帧可复现旧版提前放行的行为，历史故障的真实帧和供应商后续行为仍未验证。仅当固定上游已覆盖等价的安全边界、策略、计费、诊断及入口回归时，按根维护文档登记替代依据并退役。
