package openai

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

type responsesSSEFrame struct {
	event *dto.ResponsesStreamResponse
	data  string
}

// Only the scanner's data owner touches the prefix until the scanner joins.
// Delay accounting too: observing even a failed terminal can change vendor
// tool counters, image counts and the response model on the shared RelayInfo.
type responsesSSEPrefix struct {
	accumulator    *service.ResponsesUsageAccumulator
	open, failure  bool
	frames         []responsesSSEFrame
	bytes          int
	id             string
	eventStatus    int
	categoryStatus int
}

func (p *responsesSSEPrefix) flush(c *gin.Context) error {
	p.open = false
	var err error
	for _, frame := range p.frames {
		p.accumulator.Observe(frame.event, common.StringToByteSlice(frame.data))
		if err == nil {
			err = helper.ResponseChunkData(c, *frame.event, frame.data)
		}
	}
	p.frames = nil
	return err
}

func (p *responsesSSEPrefix) hold(event *dto.ResponsesStreamResponse, data string) bool {
	if p.failure || len(p.frames) >= 8 || len(data) > (64<<10)-p.bytes {
		return false
	}
	var status string
	if r := event.Response; r != nil {
		if len(r.Status) != 0 && common.Unmarshal(r.Status, &status) != nil {
			return false
		}
		if len(r.Output) > 0 || r.IncompleteDetails != nil || (p.id != "" && r.ID != "" && p.id != r.ID) {
			return false
		}
		if r.ID != "" {
			p.id = r.ID
		}
	}
	switch event.Type {
	case "response.created", "response.in_progress", "response.queued":
		if event.Response == nil || (status != "" && status != "queued" && status != "in_progress") {
			return false
		}
	case "response.failed", "response.done", "response.completed":
		if event.Response == nil {
			return false
		}
		if status != "failed" && !(event.Type == "response.failed" && status == "" && event.Response.Error != nil) {
			return false
		}
		p.failure = true
	case "error", "response.error":
		if status != "" && status != "failed" {
			return false
		}
		p.failure = true
	default:
		return false
	}
	// Inspect the original envelope. DTOs can drop vendor fields, and the
	// diagnostic allowlist deliberately hides untrusted codes and types.
	var raw map[string]any
	if common.UnmarshalJsonStr(data, &raw) != nil || !p.safeEnvelope(raw, false) {
		return false
	}
	p.frames = append(p.frames, responsesSSEFrame{event, data})
	p.bytes += len(data)
	return true
}

// Only metadata, request settings, empty output and zero-valued usage can
// precede a replay. In particular, even an unfinished output item counts.
func (p *responsesSSEPrefix) safeEnvelope(fields map[string]any, response bool) bool {
	for key, value := range fields {
		if value == nil {
			continue
		}
		switch key {
		case "response":
			r, ok := value.(map[string]any)
			if response || !ok || !p.safeEnvelope(r, true) {
				return false
			}
		case "output":
			if items, ok := value.([]any); !ok || len(items) != 0 {
				return false
			}
		case "usage":
			if !zeroResponsesUsage(value) {
				return false
			}
		case "error":
			err, ok := value.(map[string]any)
			if !p.failure || !ok || !p.safeError(err, true) {
				return false
			}
		case "response_id":
			if id, ok := value.(string); !ok || p.id != "" && p.id != id {
				return false
			}
		case "type", "sequence_number", "event_id", "id", "object", "created_at", "completed_at", "model", "obfuscation", "status":
		case "status_code", "http_status", "http_status_code", "code", "error_code", "error_type", "message", "param":
			if !p.failure {
				return false
			}
		case "reasoning", "text":
			config, ok := value.(map[string]any)
			if !response || !ok {
				return false
			}
			for k, v := range config {
				switch k {
				case "effort", "verbosity", "format", "generate_summary":
				case "summary":
					if v != nil && v != "auto" && v != "concise" && v != "detailed" {
						return false
					}
				default:
					return false
				}
			}
		case "background":
			if value != false {
				return false
			}
		case "conversation", "instructions", "max_output_tokens", "max_tool_calls", "metadata", "parallel_tool_calls",
			"previous_response_id", "prompt", "prompt_cache_key", "prompt_cache_retention", "safety_identifier", "service_tier",
			"store", "temperature", "tool_choice", "tools", "top_logprobs", "top_p", "truncation", "user", "context_management":
			if !response {
				return false
			}
		default:
			return false
		}
	}
	return !p.failure || p.safeError(fields, false)
}

func zeroResponsesUsage(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case float64:
		return v == 0
	case map[string]any:
		for _, field := range v {
			if !zeroResponsesUsage(field) {
				return false
			}
		}
		return true
	}
	return false
}

var responsesErrorSeparators = strings.NewReplacer(" ", "_", "-", "_", ".", "_")

func (p *responsesSSEPrefix) safeError(fields map[string]any, nested bool) bool {
	for key, value := range fields {
		if value == nil {
			continue
		}
		switch key {
		case "param":
			if value != "" {
				return false
			}
		case "type":
			if !nested {
				continue
			}
		case "code", "error_code", "error_type", "message":
		case "status", "status_code", "http_status", "http_status_code":
			if key == "status" && !nested && value == "failed" {
				continue
			}
			var status int
			switch v := value.(type) {
			case string:
				if len(v) == 3 {
					status, _ = strconv.Atoi(v)
				}
			case float64:
				if v >= 400 && v <= 599 && v == float64(int(v)) {
					status = int(v)
				}
			}
			if status < 400 || status > 599 || p.eventStatus != 0 && p.eventStatus != status {
				return false
			}
			p.eventStatus = status
			continue
		default:
			if nested {
				return false
			}
			continue
		}
		text, ok := value.(string)
		if !ok {
			return false
		}
		label := strings.ToLower(strings.TrimSpace(text))
		label = responsesErrorSeparators.Replace(label)
		if operation_setting.IsAlwaysSkipRetryCode(types.ErrorCode(label)) {
			return false
		}
		for _, blocked := range []string{
			"invalid", "unsupported", "not_supported", "argument", "parameter", "bad_request", "unprocessable", "validation",
			"context_length", "context_window", "context_limit", "context_size", "too_long", "too_large", "too_small", "too_many_tokens", "token_limit", "max_tokens", "max_output_tokens",
			"policy", "safety", "sensitive", "content_filter", "moderation", "blocked", "violation", "quota", "billing", "permission", "auth", "denied",
			"not_found", "not_active", "already_completed", "cancel", "incomplete", "malformed", "bad_image", "image_parse", "empty_image", "参数", "上下文", "内容审核", "敏感词",
		} {
			if strings.Contains(label, blocked) {
				return false
			}
		}
		if key == "message" {
			continue
		}
		var status int
		switch label {
		case "server_error", "internal_server_error", "internal_error", "api_error", "upstream_error":
			status = 500
		case "rate_limit_error", "rate_limit_exceeded", "rate_limit", "too_many_requests":
			status = 429
		case "overloaded_error", "service_unavailable", "server_overloaded":
			status = 503
		case "bad_gateway":
			status = 502
		case "request_timeout":
			status = 408
		case "timeout", "upstream_timeout", "gateway_timeout":
			status = 504
		default:
			if n, err := strconv.Atoi(label); err == nil && n >= 400 && n <= 599 {
				status = n
			}
		}
		if status != 0 && status != 500 && p.categoryStatus != 0 && p.categoryStatus != 500 && status != p.categoryStatus {
			return false
		}
		if status != 0 && (p.categoryStatus == 0 || status != 500) {
			p.categoryStatus = status
		}
	}
	return true
}

func (p *responsesSSEPrefix) shouldRetry(c *gin.Context, info *relaycommon.RelayInfo) bool {
	stream := info.StreamStatus
	failures := stream.ResponsesFailures()
	if len(failures) != 1 || failures[0].HasOutput || failures[0].EventStatus != p.eventStatus ||
		stream.HasErrors() || c.Request.Context().Err() != nil || c.GetBool("stream_ping_failed") ||
		(stream.EndReason != relaycommon.StreamEndReasonEOF && stream.EndReason != relaycommon.StreamEndReasonDone) {
		return false
	}
	failure := failures[0]
	status, basis := p.eventStatus, "event_status"
	if status != 0 && operation_setting.IsAlwaysSkipRetryStatusCode(p.categoryStatus) {
		return false
	}
	if status == 0 {
		status, basis = p.categoryStatus, "error_category"
	}
	if status == 0 {
		if failure.Event != "response.failed" {
			return false
		}
		basis = "unknown_disabled"
		if common.GetEnvOrDefaultBool("RESPONSES_SSE_RETRY_UNKNOWN", false) {
			status, basis = http.StatusInternalServerError, "unknown_fallback"
		}
	}
	decision := service.PolicyDecision{Action: "stop", Reason: "unknown_disabled", Source: "system"}
	if status != 0 {
		// The synthetic error is local to the policy query. Never pass it to
		// channel health, error logs, plugins or the downstream error path.
		probe := types.NewErrorWithStatusCode(errors.New("Responses SSE failure"), types.ErrorCodeBadResponseStatusCode, status)
		decision = service.DecideRelayRetry(c, probe, info.ResponsesSSERetry.Remaining)
	}
	service.RequestPolicy(c).AddEvent(service.PolicyEvent{
		ChannelID: failure.ChannelID, Status: failure.EventStatus, PolicyStatus: status, PolicyBasis: basis,
		ErrorSource: "upstream", Decision: decision, Health: "unchanged",
	})
	logger.LogWarn(c, common.LogText("responses_sse_retry attempt=%d channel_id=%d policy_basis=%s policy_status=%d action=%s reason=%s",
		failure.Attempt, failure.ChannelID, basis, status, decision.Action, decision.Reason))
	return decision.Action == "retry"
}
