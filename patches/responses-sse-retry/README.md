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

## 排查与验证

按请求 ID 串联 `responses_failure`、`responses_sse_retry` 和重试后的 `responses_sse_result`。`http_status` 为真实 HTTP 状态，`event_status` 仅在事件明确给出时出现。`policy_basis` 表示 `event_status`、`error_category`、`unknown_fallback` 或 `unknown_disabled`。`policy_status` 仅用于查询策略，未查时服务日志为 0，管理员记录省略。`attempt`、`channel_id`、`action` 和 `reason` 标识尝试与决策，`attempts` 和 `success` 标识最终结果。流内推断不会触发渠道禁用。无重放机会时仍可查看原失败诊断和最终流状态。

管理员消费记录的 `admin_info.request_policy` 保留选渠和决策，`admin_info.responses_failures` 附带此前最多 32 次重放的脱敏诊断及当前尝试诊断。普通用户和令牌日志不含这些字段。不要开启原始帧调试或复制上游载荷排查。

从维护根运行 `GOWORK=off GOFLAGS=-timeout=20m python3 tools/patchset.py test --target .work/application`。契约使用本地模拟上游、临时 SQLite 和内存 Redis，覆盖恢复、停止、耗尽、交付顺序、结算和日志隔离，并运行旧组回归。仅当固定上游已覆盖等价的安全边界、策略、计费、诊断及入口回归时，按根维护文档登记替代依据并退役。
