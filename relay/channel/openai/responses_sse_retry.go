package openai

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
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
	relaycommon.ResponsesRetryBlock
}

// The first disqualifier can precede the failure by many events. Only fixed
// labels may reach the failure log. Never use an upstream key or value here.
func (p *responsesSSEPrefix) block(reason string) bool {
	if p.RetryBlockReason == "" {
		p.RetryBlockReason = reason
	}
	return false
}

// A failed write stops delivery, but retained frames still count for usage.
func (p *responsesSSEPrefix) flush(c *gin.Context, err error) error {
	p.open = false
	for _, frame := range p.frames {
		p.accumulator.Observe(frame.event, common.StringToByteSlice(frame.data))
		if err == nil {
			err = helper.ResponseChunkData(c, *frame.event, frame.data)
		}
	}
	p.frames = nil
	return err
}

// Map decoding alone loses duplicate members, including escaped spellings.
// Bound the extra walk of nested settings as well as the frame size.
func uniqueResponsesKeys(value ojson.Result, depth int) bool {
	if depth > 64 {
		return false
	}
	seen := make(map[string]bool)
	for key, child := range value.All() {
		if key.Type == ojson.String {
			if seen[key.Str] {
				return false
			}
			seen[key.Str] = true
		}
		if child.Type == ojson.JSON && !uniqueResponsesKeys(child, depth+1) {
			return false
		}
	}
	return true
}

func responsesKeepalive(kind string) bool {
	switch kind {
	case "ping", "response.ping", "response.heartbeat", "keepalive":
		return true
	}
	return false
}

// Only called for the four known wire types. An empty issue admits the notice.
func responsesKeepaliveIssue(kind string, event *dto.ResponsesStreamResponse, raw map[string]any, root ojson.Result) string {
	if event == nil {
		return "decode_failed"
	}
	if event.Response != nil {
		return "response_payload"
	}
	value, present := raw["sequence_number"]
	if kind != "keepalive" {
		if present || event.SequenceNumber != nil {
			return "unexpected_sequence"
		}
		if len(raw) != 1 {
			return "extra_field"
		}
		return ""
	}
	if !present {
		// Some providers send only the wire type. Never infer a missing sequence.
		if len(raw) == 1 && event.SequenceNumber == nil {
			return ""
		}
		return "extra_field"
	}
	if value == nil {
		return "sequence_null"
	}
	// A float64 map value loses the integer spelling and precision.
	seq, err := strconv.ParseUint(root.Get("sequence_number").Raw, 10, strconv.IntSize)
	if err != nil || event.SequenceNumber == nil || *event.SequenceNumber < 0 {
		return "sequence_invalid"
	}
	if uint64(*event.SequenceNumber) != seq {
		return "sequence_mismatch"
	}
	if len(raw) != 2 {
		return "extra_field"
	}
	return ""
}

// Check the wire type even if the typed decoder rejected the frame. Such a
// frame can refine the diagnostic but can never enter the prefix.
func (p *responsesSSEPrefix) checkEnvelope(data string, event *dto.ResponsesStreamResponse) (map[string]any, bool) {
	if p.RetryBlockReason != "" {
		return nil, false
	}
	var raw map[string]any
	if common.UnmarshalJsonStr(data, &raw) != nil {
		return nil, p.block("invalid_json")
	}
	root := ojson.Parse(data)
	if !root.IsObject() || !uniqueResponsesKeys(root, 0) {
		return nil, p.block("invalid_envelope")
	}
	value, present := raw["type"]
	if !present {
		return nil, p.block("missing_event_type")
	}
	kind, ok := value.(string)
	if !ok || event != nil && event.Type != kind {
		return nil, p.block("invalid_event_type")
	}
	if kind == "" {
		return nil, p.block("empty_event_type")
	}
	if responsesKeepalive(kind) {
		if issue := responsesKeepaliveIssue(kind, event, raw, root); issue != "" {
			p.KeepaliveType, p.KeepaliveIssue = strings.Clone(kind), issue
			return nil, p.block("invalid_keepalive")
		}
	}
	if event == nil {
		return nil, p.block("invalid_json")
	}
	return raw, true
}

func (p *responsesSSEPrefix) hold(event *dto.ResponsesStreamResponse, data string) bool {
	switch {
	case p.RetryBlockReason != "":
		return false
	case p.failure:
		switch event.Type {
		case "error", "response.error", "response.failed", "response.done", "response.completed", "response.incomplete", "response.cancelled", "response.canceled":
			return p.block("multiple_terminals")
		}
		return p.block("after_failure")
	case len(p.frames) >= 8:
		return p.block("frame_limit")
	case len(data) > (64<<10)-p.bytes:
		return p.block("byte_limit")
	}
	raw, ok := p.checkEnvelope(data, event)
	if !ok {
		return false
	}
	if !responsesKeepalive(event.Type) && !p.safeResponse(event, raw) {
		return false
	}
	p.frames = append(p.frames, responsesSSEFrame{event, data})
	p.bytes += len(data)
	return true
}

func (p *responsesSSEPrefix) safeResponse(event *dto.ResponsesStreamResponse, raw map[string]any) bool {
	var status string
	if r := event.Response; r != nil {
		if len(r.Status) != 0 && common.Unmarshal(r.Status, &status) != nil {
			return p.block("invalid_response_status")
		}
		if len(r.Output) > 0 {
			return p.block("response_output")
		}
		if r.IncompleteDetails != nil {
			return p.block("incomplete_details")
		}
		if p.id != "" && r.ID != "" && p.id != r.ID {
			return p.block("response_id_mismatch")
		}
		if r.ID != "" {
			p.id = r.ID
		}
	}
	switch event.Type {
	case "response.created", "response.in_progress", "response.queued":
		if event.Response == nil {
			return p.block("missing_response")
		}
		if status != "" && status != "queued" && status != "in_progress" {
			return p.block("initial_status")
		}
		if outer, present := raw["status"]; present && outer != status {
			return p.block("initial_status")
		}
	case "response.failed", "response.done", "response.completed":
		if event.Response == nil {
			return p.block("missing_response")
		}
		if status != "failed" && !(event.Type == "response.failed" && status == "" && event.Response.Error != nil) {
			return p.block("terminal_status")
		}
		p.failure = true
	case "error", "response.error":
		if status != "" && status != "failed" {
			return p.block("terminal_status")
		}
		p.failure = true
	case "response.incomplete", "response.cancelled", "response.canceled":
		return p.block("other_terminal")
	default:
		switch {
		case strings.HasPrefix(event.Type, "response.reasoning_"):
			return p.block("reasoning_event")
		case strings.HasPrefix(event.Type, "response.image_generation_call."):
			return p.block("image_event")
		case strings.Contains(event.Type, "_call.") || strings.Contains(event.Type, "_call_"):
			return p.block("tool_event")
		case strings.HasPrefix(event.Type, "response.output_"), strings.HasPrefix(event.Type, "response.content_part."), strings.HasPrefix(event.Type, "response.refusal."):
			return p.block("output_event")
		}
		return p.block("unknown_event")
	}
	return p.safeEnvelope(raw, false)
}

// Only metadata, request settings, empty output and zero-valued usage can
// precede a replay. In particular, even an unfinished output item counts.
func (p *responsesSSEPrefix) safeEnvelope(fields map[string]any, response bool) bool {
	// A frame may violate multiple rules. Map iteration must not choose the label.
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		switch key {
		case "image":
			config, ok := value.(map[string]any)
			compression := config["context_compression"]
			if !response || !ok || len(config) != 1 || (compression != "enabled" && compression != "disabled") {
				return p.block("invalid_image_config")
			}
		case "prompt_cache_options":
			if !response || !safePromptCacheOptions(value) {
				return p.block("invalid_cache_options")
			}
		case "response":
			r, ok := value.(map[string]any)
			if response || !ok {
				return p.block("invalid_response")
			}
			if !p.safeEnvelope(r, true) {
				return false
			}
		case "output":
			if value == nil {
				continue
			}
			if items, ok := value.([]any); !ok || len(items) != 0 {
				return p.block("response_output")
			}
		case "tool_usage":
			return p.block("tool_usage")
		case "usage":
			if !zeroResponsesUsage(value) {
				return p.block("unsafe_usage")
			}
		case "error":
			if value == nil {
				continue
			}
			err, ok := value.(map[string]any)
			if !p.failure || !ok {
				return p.block("invalid_error")
			}
			if !p.safeError(err, true) {
				return false
			}
		case "response_id":
			if id, ok := value.(string); !ok || p.id != "" && p.id != id {
				return p.block("response_id_mismatch")
			}
		case "type":
			if response {
				return p.block("invalid_event_type")
			}
		case "sequence_number", "event_id", "id", "object", "created_at", "completed_at", "model", "obfuscation", "status":
		case "status_code", "http_status", "http_status_code", "code", "error_code", "error_type", "message", "param":
			if !p.failure {
				return p.block("unexpected_error_field")
			}
		case "reasoning", "text":
			if value == nil && response {
				continue
			}
			config, ok := value.(map[string]any)
			if !response || !ok {
				return p.block("invalid_text_or_reasoning")
			}
			for k, v := range config {
				switch k {
				case "effort", "verbosity", "format", "generate_summary":
				case "summary":
					if v != nil && v != "auto" && v != "concise" && v != "detailed" {
						return p.block("invalid_text_or_reasoning")
					}
				default:
					return p.block("invalid_text_or_reasoning")
				}
			}
		case "background":
			if value != nil && value != false {
				return p.block("background")
			}
		case "incomplete_details":
			if !response || value != nil {
				return p.block("incomplete_details")
			}
		case "conversation", "instructions", "max_output_tokens", "max_tool_calls", "metadata", "parallel_tool_calls",
			"previous_response_id", "prompt", "prompt_cache_key", "prompt_cache_retention", "safety_identifier", "service_tier",
			"store", "temperature", "tool_choice", "tools", "top_logprobs", "top_p", "truncation", "user", "context_management":
			if !response {
				return p.block("misplaced_setting")
			}
		default:
			if !response {
				return p.block("unknown_event_field")
			}
			switch key {
			case "access_programs":
				return p.block("access_policy")
			case "input_transformations":
				return p.block("reasoning_transformations")
			case "moderation":
				return p.block("moderation_result")
			case "prompt_cache_diagnostics":
				return p.block("cache_diagnostics")
			}
			switch value.(type) {
			case nil:
				return p.block("unknown_response_null")
			case map[string]any:
				return p.block("unknown_response_object")
			case []any:
				return p.block("unknown_response_array")
			default:
				return p.block("unknown_response_scalar")
			}
		}
	}
	return !p.failure || p.safeError(fields, false)
}

// Response.prompt_cache_options describes applied settings, not cache usage.
func safePromptCacheOptions(value any) bool {
	if value == nil {
		return true
	}
	options, ok := value.(map[string]any)
	if !ok || (options["mode"] != "implicit" && options["mode"] != "explicit") ||
		(options["ttl"] != "30m" && options["ttl"] != "12h") {
		return false
	}
	id, present := options["comparison_response_id"]
	if !present {
		return len(options) == 2
	}
	_, isString := id.(string)
	return len(options) == 3 && (id == nil || isString)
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
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		if value == nil {
			continue
		}
		switch key {
		case "param":
			if value != "" {
				return p.block("error_param")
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
			if status < 400 || status > 599 {
				return p.block("invalid_error_status")
			}
			if p.eventStatus != 0 && p.eventStatus != status {
				return p.block("status_conflict")
			}
			p.eventStatus = status
			continue
		default:
			if nested {
				return p.block("unknown_error_field")
			}
			continue
		}
		text, ok := value.(string)
		if !ok {
			return p.block("invalid_error")
		}
		label := strings.ToLower(strings.TrimSpace(text))
		label = responsesErrorSeparators.Replace(label)
		if operation_setting.IsAlwaysSkipRetryCode(types.ErrorCode(label)) {
			return p.block("excluded_code")
		}
		for _, blocked := range []string{
			"invalid", "unsupported", "not_supported", "argument", "parameter", "bad_request", "unprocessable", "validation",
			"context_length", "context_window", "context_limit", "context_size", "too_long", "too_large", "too_small", "too_many_tokens", "token_limit", "max_tokens", "max_output_tokens",
			"policy", "safety", "sensitive", "content_filter", "moderation", "blocked", "violation", "quota", "billing", "permission", "auth", "denied",
			"not_found", "not_active", "already_completed", "cancel", "incomplete", "malformed", "bad_image", "image_parse", "empty_image", "参数", "上下文", "内容审核", "敏感词",
		} {
			if strings.Contains(label, blocked) {
				return p.block("business_error")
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
			return p.block("category_conflict")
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
	switch {
	case len(failures) != 1:
		return p.block("failure_count")
	case failures[0].HasOutput:
		return p.block("observed_output")
	case failures[0].EventStatus != p.eventStatus:
		return p.block("status_mismatch")
	case c.Request.Context().Err() != nil || stream.EndReason == relaycommon.StreamEndReasonClientGone:
		return p.block("client_cancelled")
	case c.GetBool("stream_ping_failed") || stream.EndReason == relaycommon.StreamEndReasonPingFail:
		return p.block("ping_failed")
	case stream.HasErrors():
		return p.block("stream_error")
	case stream.EndReason == relaycommon.StreamEndReasonScannerErr:
		return p.block("scanner_error")
	case stream.EndReason == relaycommon.StreamEndReasonTimeout:
		return p.block("stream_timeout")
	case stream.EndReason != relaycommon.StreamEndReasonEOF && stream.EndReason != relaycommon.StreamEndReasonDone:
		return p.block("abnormal_end")
	}
	failure := failures[0]
	status, basis := p.eventStatus, "event_status"
	if status != 0 && operation_setting.IsAlwaysSkipRetryStatusCode(p.categoryStatus) {
		return p.block("excluded_category")
	}
	if status == 0 {
		status, basis = p.categoryStatus, "error_category"
	}
	if status == 0 {
		if failure.Event != "response.failed" {
			return p.block("unclassified_event")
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
