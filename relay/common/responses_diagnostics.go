package common

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// ResponsesRetryBlock describes the first disqualifier of a single SSE attempt.
type ResponsesRetryBlock struct {
	RetryBlockReason string `json:"retry_block_reason,omitempty"`
	KeepaliveType    string `json:"keepalive_type,omitempty"`
	KeepaliveIssue   string `json:"keepalive_issue,omitempty"`
}

// ResponsesFailure is safe for the server log and the admin projection only.
type ResponsesFailure struct {
	Transport            string `json:"transport"`
	ChannelID            int    `json:"channel_id"`
	Attempt              int    `json:"attempt"`
	HTTPStatus           int    `json:"http_status,omitempty"`
	Event                string `json:"event"`
	EventStatus          int    `json:"event_status,omitempty"`
	Code                 string `json:"code,omitempty"`
	ErrorType            string `json:"error_type,omitempty"`
	Reason               string `json:"reason"`
	HasOutput            bool   `json:"has_output"`
	Rejected             bool   `json:"rejected,omitempty"`
	FailedResponseStatus string `json:"failed_response_status,omitempty"`
	ResponsesRetryBlock
}

func (s *StreamStatus) ResponsesFailures() []ResponsesFailure {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.responsesFailures)
}

// ObserveResponsesEvent runs on the stream owner, after WebSocket attribution
// and before any client-facing error defaults. A successful upgrade is HTTP 101.
func (info *RelayInfo) ObserveResponsesEvent(ctx context.Context, event *dto.ResponsesStreamResponse, raw []byte, httpStatus int, rejected bool) {
	s := info.StreamStatus
	if s == nil {
		return
	}
	if !s.responsesOutput && responsesHasOutput(event, raw) {
		s.responsesOutput = true
	}
	switch event.Type {
	case "error", "response.error", "response.failed":
	case "response.done", "response.completed", "response.incomplete":
		var status string
		if event.Response == nil || common.Unmarshal(event.Response.Status, &status) != nil || status != "failed" {
			return
		}
	default:
		return
	}
	failure := ResponsesFailure{
		Transport: "sse", ChannelID: info.GetChannelID(), Attempt: info.RetryIndex + 1,
		HTTPStatus: httpStatus, Event: event.Type, HasOutput: s.responsesOutput, Rejected: rejected,
	}
	if httpStatus == http.StatusSwitchingProtocols {
		failure.Transport = "websocket"
	} else if info.ResponsesSSERetry != nil {
		failure.Attempt = info.ResponsesSSERetry.Attempt
	}
	if failure.Transport == "sse" && event.Type == "response.failed" {
		// Classify the event itself, independently of the final stream outcome.
		var status string
		switch r := event.Response; {
		case r == nil:
			failure.FailedResponseStatus = "no_response"
		case len(r.Status) == 0:
			failure.FailedResponseStatus = "missing"
		case common.Unmarshal(r.Status, &status) == nil && status == "failed":
			failure.FailedResponseStatus = "failed"
		default:
			failure.FailedResponseStatus = "other"
		}
	}
	failure.readError(raw)
	// Some providers send both error and response.failed. Bound repeats per attempt.
	s.mu.Lock()
	if len(s.responsesFailures) >= 4 || slices.Contains(s.responsesFailures, failure) {
		s.mu.Unlock()
		return
	}
	s.responsesFailures = append(s.responsesFailures, failure)
	s.mu.Unlock()
	if failure.Transport == "websocket" {
		failure.log(ctx)
	}
}

// SSE observation precedes prefix validation. Finalize once after the scanner
// joins, so deduplication, the warning and the admin record agree even when a
// later frame or the stream ending disqualifies an otherwise safe failure.
func (s *StreamStatus) LogResponsesSSEFailures(ctx context.Context, block ResponsesRetryBlock) {
	s.mu.Lock()
	for i := range s.responsesFailures {
		s.responsesFailures[i].ResponsesRetryBlock = block
	}
	failures := slices.Clone(s.responsesFailures)
	s.mu.Unlock()
	for _, failure := range failures {
		failure.log(ctx)
	}
}

func (failure ResponsesFailure) log(ctx context.Context) {
	data, _ := common.Marshal(failure)
	logger.LogWarn(ctx, common.LogText("responses_failure %s", data))
}

func responsesHasOutput(event *dto.ResponsesStreamResponse, raw []byte) bool {
	switch event.Type {
	case "response.output_text.delta", "response.refusal.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta", "response.custom_tool_call_input.delta", "response.mcp_call_arguments.delta",
		"response.code_interpreter_call_code.delta", "response.audio.delta", "response.output_audio.delta", "response.audio_transcript.delta":
		return event.Delta != ""
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		return event.Text != nil && *event.Text != ""
	case "response.function_call_arguments.done", "response.mcp_call_arguments.done":
		return event.Arguments != nil && *event.Arguments != ""
	case "response.custom_tool_call_input.done":
		return event.Input != nil && *event.Input != ""
	case "response.content_part.added", "response.content_part.done", "response.reasoning_summary_part.done":
		return event.Part != nil && event.Part.Text != ""
	case "response.image_generation_call.partial_image":
		return ojson.GetBytesNoCopy(raw, "partial_image_b64").Str != ""
	case "response.refusal.done":
		return ojson.GetBytesNoCopy(raw, "refusal").Str != ""
	case dto.ResponsesOutputTypeItemAdded, dto.ResponsesOutputTypeItemDone:
		return event.Item != nil && responsesItemHasOutput(event.Item)
	case "response.failed", "response.error", "error", "response.done", "response.completed", "response.incomplete":
		if event.Response != nil {
			for i := range event.Response.Output {
				if responsesItemHasOutput(&event.Response.Output[i]) {
					return true
				}
			}
		}
	}
	return false
}

func responsesItemHasOutput(item *dto.ResponsesOutput) bool {
	for _, part := range item.Content {
		if part.Text != "" {
			return true
		}
	}
	for _, part := range item.Summary {
		if part.Text != "" {
			return true
		}
	}
	if item.Result != "" {
		return true
	}
	if !strings.HasSuffix(item.Type, "_call") {
		return false
	}
	if item.Name != "" || item.Status == "completed" {
		return true
	}
	for _, value := range []common.RawMessage{item.Arguments, item.Input, item.Action, item.Code} {
		if len(value) != 0 && string(value) != `""` && string(value) != "null" {
			return true
		}
	}
	return false
}

func responsesErrorStatus(raw []byte, prefix string) int {
	for _, field := range []string{"status", "status_code", "http_status", "http_status_code"} {
		v := ojson.GetBytesNoCopy(raw, prefix+field)
		text := cmp.Or(v.Str, v.Raw)
		if len(text) != 3 {
			continue
		}
		if n, err := strconv.Atoi(text); err == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	return 0
}

func (f *ResponsesFailure) readError(raw []byte) {
	// Never serialize a provider object. In particular, a plausible-looking
	// identifier may itself be a key, user name, or fragment of model output.
	var message string
	for _, prefix := range []string{"response.error.", "error.", "response.", ""} {
		if f.EventStatus == 0 {
			f.EventStatus = responsesErrorStatus(raw, prefix)
		}
		if f.Code == "" {
			f.Code = responsesErrorLabel(ojson.GetBytesNoCopy(raw, prefix+"code").Str)
		}
		if f.Code == "" {
			f.Code = responsesErrorLabel(ojson.GetBytesNoCopy(raw, prefix+"error_code").Str)
		}
		if f.ErrorType == "" {
			field := "type"
			if prefix == "" || prefix == "response." {
				field = "error_type"
			}
			f.ErrorType = responsesErrorLabel(ojson.GetBytesNoCopy(raw, prefix+field).Str)
		}
		if message == "" {
			message = ojson.GetBytesNoCopy(raw, prefix+"message").Str
		}
	}
	text := strings.ToLower(message[:min(len(message), 256)])
	switch {
	case strings.Contains(text, "rate limit"), strings.Contains(text, "too many requests"):
		f.Reason = "rate_limit"
	case strings.Contains(text, "timeout"), strings.Contains(text, "timed out"):
		f.Reason = "timeout"
	case strings.Contains(text, "overloaded"), strings.Contains(text, "capacity"):
		f.Reason = "overloaded"
	case strings.Contains(text, "context length"), strings.Contains(text, "context window"):
		f.Reason = "context_limit"
	default:
		f.Reason = cmp.Or(f.Code, f.ErrorType, "upstream_failure")
	}
}

func responsesErrorLabel(value string) string {
	switch value {
	case "invalid_request_error", "invalid_input", "invalid_value", "invalid_api_key", "authentication_error", "permission_denied", "permission_error",
		"rate_limit_error", "rate_limit_exceeded", "rate_limit", "too_many_requests", "insufficient_quota", "quota_exceeded", "billing_hard_limit_reached",
		"context_length_exceeded", "content_filter", "content_policy_violation", "model_not_found", "unsupported_parameter",
		"previous_response_not_found", "response_not_found", "response_not_active", "response_already_completed",
		"server_error", "internal_server_error", "internal_error", "api_error", "upstream_error", "overloaded_error",
		"service_unavailable", "server_overloaded", "timeout", "request_timeout", "upstream_timeout", "gateway_timeout", "bad_gateway", "upstream_failure":
		return strings.Clone(value)
	}
	return ""
}
