# Responses SSE 交付前重试

这是 Ricky-Hao/new-api 的本地补丁。兼容上游可能返回 HTTP 200，在初始化后以 `response.failed` 和 EOF 结束。原网关此时已经发出响应 ID，并按失败终态结算。此组依赖 [`responses-failure-logs`](../responses-failure-logs/README.md) 的逐次诊断、事件状态提取和脱敏记录，使用原控制器的选渠、次数预算和 `DecideRelayRetry`。固定来源和顺序见根清单。

## 启停和代价

在网关进程环境中设置 `RESPONSES_SSE_RETRY_UNKNOWN=true` 并重启实例。还须允许自动重试状态 500 且有剩余重试次数。设为 `false` 或移除后重启，恢复默认关闭。此开关只控制无法归类且无明确错误状态的 `response.failed`。有明确状态或可辨认错误类别的安全失败始终查原策略。将 `RetryTimes` 设为 0 会关闭全局重试，也影响其他接口。

每次尝试重新选渠，可能仍选到原渠道，可能重复调用并产生上游费用。单组 `RetryTimes=3` 最多共 4 次请求。若每次 60 秒才失败，整次请求可能约 4 分钟或更久。检查客户端、反向代理及网关超时，保持原有心跳设置。心跳只能维持连接，无法延长客户端总时限。上游没有报告用量或工具执行不保证上游免费或未执行。对可能产生外部副作用的请求需评估重复执行风险。

## 交付边界

- 仅限原生 `POST /v1/responses` HTTP 200 SSE 处理路径。直接非 200、非流、协议转换、WebSocket 与没有数据事件的空流沿用原逻辑。已交付业务事件、客户端取消、心跳或写入失败、严格会话、固定单次渠道或预算耗尽均不能重放。
- 仅暂存安全的 `response.created`、`response.queued`、`response.in_progress` 和单个候选失败，合计至多 8 帧、64 KiB，从第一帧起至多 30 秒。心跳照常发送。遇到首个其他事件、超限或无法判断时，按序放行并关闭本次重试窗口。时间从首个数据帧开始，等待上游首帧的时间另计。`frt` 记录最终尝试的首个上游数据帧相对整个请求开始的时间，不代表客户端可见输出时间。
- 仅在 EOF 或 `[DONE]` 干净结束后考虑重放。识别 `response.failed`、`response.error`、`error` 及明确标为 `failed` 的 `response.done` / `response.completed`。无失败事件的 EOF、`incomplete`、取消、解析异常、冲突状态、多终态或携带专用轮次或推理响应头的流均不重放。非空输出项、推理、图像、工具执行、非零用量和未知扩展字段都按不安全处理。
- 直接检查原始字段，排除参数、上下文、内容政策等可辨认的业务错误和系统排除码。明确的事件 HTTP 错误状态优先。无状态时，服务端内部错误参考 500，过载或不可用参考 503，网关错误参考 502，限流参考 429，超时参考 408 或 504。504、524 等系统排除仍生效。分类是保守判断，供应商自定义描述可能导致漏判。确认具体错误语义后再调整分类。
- 复用一次预扣。舍弃的帧不进入回复插件和用量累加器。最终流按原协议交付一次，沿用原结算或退款规则。按量计费无输出、无用量的失败可为零，固定请求费及实际产生的工具费仍按原定价结算。后续选渠或 HTTP 请求若直接失败，沿用原错误处理。

## 缓存配置的兼容范围

以 openai/openai-python 固定提交 `59acf71bc9c45061d41ca8b929d7c36368ed77a9` 为据，[创建事件](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response_created_event.py)和[失败事件](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response_failed_event.py)的 `response` 都是 [Response](https://github.com/openai/openai-python/blob/59acf71bc9c45061d41ca8b929d7c36368ed77a9/src/openai/types/responses/response.py)。`prompt_cache_options` 表示已应用的配置。当前 `relaykit/dto/openai_response.go` 的响应结构不保留该字段，原先检查原始帧时会把它当作未知扩展，导致初始化帧或失败帧提前放行。

仅在 `response.prompt_cache_options` 接受该配置。可缺省或为 `null`。对象须有 `mode`（`implicit` 或 `explicit`）和 `ttl`（`30m` 或 `12h`），只可另带字符串或 `null` 的 `comparison_response_id`。错层、缺项、类型或枚举不符、额外键均不能据此重放。其余校验和策略照常执行。单独的 `tool_usage` 对象记录托管工具用量，可能遗漏调用，即使计数为零也拦截。未放行 `prompt_cache_diagnostics` 等其他扩展对象。

## 排查一次失败

1. 用请求 ID 查服务日志 `responses_failure`，按 `attempt` 和 `channel_id` 关联同一次尝试。有消费行时，对照 `other.admin_info.responses_failures`，其中保留此前最多 32 次重放和当前尝试的脱敏诊断。`http_status` 保留实际 HTTP 状态，`event_status` 只取事件明确提供的错误状态。`reason` 描述失败分类。
2. 若有 `retry_block_reason`，该尝试在正式策略前已失去资格。它记录首次拦截，可早于失败帧。同一尝试内多个不同失败共用此码，重复事件仍去重。SSE 在扫描、心跳和暂存检查结束后才写失败 WARN，和决策日志的先后顺序可能变化。没有观察到协议失败时不增加此诊断。WebSocket 的记录时机不变。
3. 已进入正式决策的尝试省略 `retry_block_reason`。查 `responses_sse_retry` 和 `admin_info.request_policy` 的 `action`、`reason`，包括严格会话、固定单次渠道、剩余预算耗尽和策略排除。`policy_basis` 为 `event_status`、`error_category`、`unknown_fallback` 或 `unknown_disabled`。`policy_status` 仅供策略查询，未查时服务日志为 0，管理员记录省略。流内推断不会触发渠道禁用。真正舍弃前缀并重试后，再查 `responses_sse_result` 的 `attempts` 和 `success`。

| 首次拦截位置 | `retry_block_reason` |
| --- | --- |
| 控制器未初始化、HTTP 条件、全局次数为零 | `not_initialized`、`http_status`、`retry_disabled` |
| 存在 `X-Codex-Turn-State` 或 `X-Reasoning-Included`，包括空值或多值头 | `turn_state_header`、`reasoning_header` |
| 暂存帧数、字节数、首帧后暂存超时 | `frame_limit`、`byte_limit`、`prefix_timeout` |
| 其他事件触发放行 | `output_event`、`reasoning_event`、`image_event`、`tool_event`、`other_event`、`other_terminal` |
| 响应归属、结构或状态异常 | `response_id_mismatch`、`missing_response`、`invalid_response`、`invalid_response_status`、`initial_status`、`terminal_status`、`incomplete_details`、`background` |
| 失败后又有事件或终态 | `after_failure`、`multiple_terminals` |
| 输出、推理或文本配置、工具和用量风险 | `response_output`、`invalid_text_or_reasoning`、`tool_usage`、`unsafe_usage` |
| 缓存配置、字段层级或未知扩展 | `invalid_cache_options`、`misplaced_setting`、`unknown_event_field`、`unknown_response_field`、`unknown_error_field` |
| 错误结构、错误码、业务排除或冲突 | `unexpected_error_field`、`invalid_error`、`error_param`、`invalid_error_status`、`excluded_code`、`business_error`、`status_conflict`、`category_conflict` |
| 非法 SSE 行、事件解码或原始对象解析失败 | `malformed_sse`、`invalid_json`、`invalid_envelope` |
| 取消、心跳、流错误或非正常结束 | `client_cancelled`、`ping_failed`、`stream_error`、`scanner_error`、`stream_timeout`、`abnormal_end` |
| 末端失败数量、输出、状态复核、类别排除或不适用未知兜底 | `failure_count`、`observed_output`、`status_mismatch`、`excluded_category`、`unclassified_event` |

例如只有选渠和 `stop/stream_not_successful` 时，先查同次失败的拦截码。`unknown_response_field` 可能来自更早的创建帧。`has_output=false` 只描述已识别的输出，无法排除工具、用量和未知字段风险。单凭 HTTP 200、EOF、耗时、字节数、零用量或缺少事件状态，无法还原上游帧、认定上游 HTTP 500 或解释历史失败。原始输入、输出、消息、头值和未知键名均不写入新增诊断。普通用户和令牌日志不含管理员字段，无需开启原始帧调试。

## 验证与退役

从维护根运行 `GOWORK=off GOFLAGS=-timeout=20m python3 tools/patchset.py test --target .work/application`。契约使用本地模拟上游、临时 SQLite 和内存 Redis，覆盖缓存配置、首个拦截原因、尝试归属、恢复、停止、耗尽、交付顺序、结算、退款和日志隔离，并运行旧组回归。仅当固定上游已覆盖等价的安全边界、策略、计费、诊断及入口回归时，按根维护文档登记替代依据并退役。
