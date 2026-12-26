# Responses 流内失败诊断

这是 Ricky-Hao/new-api 的本地补丁。原生 `/v1/responses` 即使 HTTP 返回 200、流以 EOF 结束，也可能收到协议失败。WebSocket 升级成功后的首帧拒绝还可能没有消费记录。本组用于等待自然复现，依赖 `response-interrupt` 的历史响应和控制事件归属判断及对应回归。补丁只读当前尝试的事件，不参与转发、重试、控制、计费、退款、健康分类或连接复用。

## 查一次请求

1. 按请求 ID 和时间查服务日志的 `WARN` 行，搜索固定标记 `responses_failure `。例如在本地日志文件执行 `grep -F 'responses_failure ' "$logfile" | grep -F -- "$request_id"`。请求 ID 在日志前缀里。WebSocket 每轮使用连接请求 ID 加 `-ws-序号`，从 0 开始。`rejected=true` 表示上游在接纳该轮之前返回 `error`，此时即使 `ERROR_LOG_ENABLED=false`、没有消费行也可查服务日志。
2. 有消费记录时，在管理员日志接口返回的对应行解析 `other`，查看 `admin_info.responses_failures` 数组。对照 `stream_status.response_status`、`end_reason` 和 `admin_info.request_policy` 的选择与停止原因。例如 `failed`、`eof`、`stop/stream_not_successful` 可同时出现。普通用户及令牌日志仍沿用原有投影，不含新增诊断。
3. 用 `channel_id`、`transport`（`sse` 或 `websocket`）和从 1 开始的 `attempt` 关联尝试。`http_status` 是上游 HTTP 响应或成功升级的 101。`event_status` 仅取事件中明确的 400–599 整数或三位数字字符串，支持 `status`、`status_code`、`http_status` 和 `http_status_code`。缺失或无效时省略，不套用网关返回值。`has_output` 表示截至该事件观察到非空文本、工具调用等输出，包括终态内的输出。它不代表客户端已确认接收，创建事件和用量本身都不算输出。

## 记录边界

完整清单中的后续组还为原生 SSE 补充[保活拒绝条件与失败终态](../responses-sse-retry/README.md#保活拒绝条件与失败终态)。这些字段只在对应的失败诊断中出现。

原生 Responses 事件包括 `error`、`response.error`、`response.failed`，以及 `response.done`、`response.completed`、`response.incomplete` 中显式的 `response.status=failed`。每次尝试最多保留四条不同诊断。旧响应、可归属的控制错误、中断回执、正常取消及单纯断流都不作为当前失败事件。握手失败、无法解码的帧和其他协议转换路径仍用原有日志。

按 `response.error`、`error`、`response`、顶层的顺序提取字段。`code` 和 `error_type` 只保留代码内白名单中的固定标识，其他值省略。`reason` 只用消息开头最多 256 字节判断限流、超时、过载或上下文限制，无法分类时用安全标识或 `upstream_failure`。不保存原消息、帧、模型输出、工具参数、请求体、凭据或 URL。分类只供排查，不证明根因。无需开启调试或主动制造故障。

## 回归与退役

从维护根运行 `GOWORK=off GOFLAGS=-timeout=20m python3 tools/patchset.py test --target .work/application`。契约覆盖实际 SSE 和 WebSocket 入口、首帧拒绝、开始后失败、无用量、敏感值和用户投影，并与中断及结算回归一起运行。仅当固定上游提供等价的两种传输诊断、首帧服务日志、归属隔离、脱敏和可见性保证，且保留等价回归时，按根维护文档登记替代依据并退役。
