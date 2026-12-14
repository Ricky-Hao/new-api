package openai

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func OaiResponsesHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// read response body
	var responsesResponse dto.OpenAIResponsesResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	err = common.Unmarshal(responseBody, &responsesResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if oaiError := responsesResponse.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return nil, types.WithOpenAIError(*oaiError, resp.StatusCode)
	}

	info.ObserveResponseModel(responsesResponse.Model)
	responseBody = rewriteSGLangResponsesCreatedAt(info, responseBody, "created_at", responsesResponse.CreatedAt)

	// 写入新的 response body
	service.IOCopyBytesGracefully(c, resp, responseBody)

	// compute usage
	usage := &dto.Usage{}
	service.ApplyResponsesUsage(usage, responsesResponse.Usage)
	// Count actual tool invocations from Output (not tool declarations).
	for _, output := range responsesResponse.Output {
		switch output.Type {
		case dto.BuildInCallWebSearchCall:
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		case dto.BuildInCallFileSearchCall:
			info.CountBillableToolCall(dto.BuildInCallFileSearchCall, "")
		case dto.BuildInCallFunctionCall:
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, output.Name)
		}
	}
	info.ApplyVendorToolUsage(responseBody)

	imageCounter := &relaycommon.ImageGenerationCallCounter{}
	for i := range responsesResponse.Output {
		imageCounter.Observe(&responsesResponse.Output[i], &i)
	}
	imageCounter.Commit(info)

	return usage, nil
}

func OaiResponsesStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse)
	}

	defer service.CloseResponseBodyGracefully(resp)

	accumulator := service.NewResponsesUsageAccumulator(info)
	prefix := responsesSSEPrefix{accumulator: accumulator}
	var options []helper.StreamScannerOption
	switch {
	case info.ResponsesSSERetry == nil:
		prefix.block("not_initialized")
	case resp.StatusCode != http.StatusOK:
		prefix.block("http_status")
	case common.RetryTimes <= 0:
		prefix.block("retry_disabled")
	case len(resp.Header.Values("X-Codex-Turn-State")) > 0:
		prefix.block("turn_state_header")
	case len(resp.Header.Values("X-Reasoning-Included")) > 0:
		prefix.block("reasoning_header")
	default:
		prefix.open = true
		options = append(options, helper.WithStreamPrefix(30*time.Second, func() error {
			prefix.block("prefix_timeout")
			return prefix.flush(c, nil)
		}, func() { prefix.block("malformed_sse") }))
	}

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {

		// 检查当前数据是否包含 completed 状态和 usage 信息
		var streamResponse dto.ResponsesStreamResponse
		if common.UnmarshalJsonStr(data, &streamResponse) != nil {
			reason := "invalid_json"
			if prefix.open && len(data) <= 64<<10 {
				_, reason = responsesPrefixEnvelope(data, nil)
			}
			prefix.block(reason)
			if writeErr := prefix.flush(c, nil); writeErr != nil {
				sr.Stop(writeErr)
				return
			}
			// Decoder errors can quote upstream values.
			err := fmt.Errorf("invalid Responses SSE frame")
			logger.LogError(c, common.LogText("failed to unmarshal stream response: %s", err.Error()))
			sr.Error(err)
			return
		}
		if streamResponse.Response != nil {
			data = string(rewriteSGLangResponsesCreatedAt(info, []byte(data), "response.created_at", streamResponse.Response.CreatedAt))
		}
		info.ObserveResponsesEvent(c, &streamResponse, common.StringToByteSlice(data), resp.StatusCode, false)
		if prefix.open && prefix.hold(&streamResponse, data) {
			// Keep the connection live without committing attempt-specific JSON.
			// The scanner serializes this with its periodic transport pings.
			if responsesKeepalive(streamResponse.Type) {
				if err := helper.PingData(c); err != nil {
					prefix.block("ping_failed")
					sr.Stop(prefix.flush(c, err))
				}
			}
			return
		}
		var writeErr error
		if prefix.open {
			writeErr = prefix.flush(c, nil)
		}
		accumulator.Observe(&streamResponse, common.StringToByteSlice(data))
		if writeErr != nil {
			sr.Stop(writeErr)
			return
		}
		if err := helper.ResponseChunkData(c, streamResponse, data); err != nil {
			sr.Stop(err)
			return
		}
		if (streamResponse.Type == "response.completed" || streamResponse.Type == "response.done") &&
			streamResponse.Response != nil && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
			sr.Done()
		}
	}, options...)

	// All scanner and heartbeat writes have joined. Only a clean end with a
	// single, explicit failure and no committed events can discard the prefix.
	retry := prefix.open && prefix.failure && prefix.blockReason == "" && prefix.shouldRetry(c, info)
	info.StreamStatus.LogResponsesSSEFailures(c, prefix.blockReason)
	if retry {
		info.ResponsesSSERetry.Retry = true
		return nil, nil
	}
	if err := prefix.flush(c, nil); err != nil {
		info.StreamStatus.RecordError(err.Error())
	}

	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
	info.StreamStatus.RequireTerminal()
	return accumulator.Finish(), nil
}

func rewriteSGLangResponsesCreatedAt(info *relaycommon.RelayInfo, payload []byte, path string, createdAt dto.IntValue) []byte {
	if info.GetChannelType() != constant.ChannelTypeSGLang {
		return payload
	}
	if !ojson.GetBytes(payload, path).Exists() {
		return payload
	}
	patched, err := ojson.SetBytes(payload, path, int(createdAt))
	if err != nil {
		return payload
	}
	return patched
}
