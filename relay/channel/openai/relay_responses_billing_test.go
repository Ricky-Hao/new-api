package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The next upstream read stays blocked until the scanner closes its body.
// The channels let the downstream writer force cancellation during the final
// callback without depending on sleeps or goroutine scheduling.
type responsesLifecycleBody struct {
	data      *strings.Reader
	waiting   chan struct{}
	closed    chan struct{}
	readOnce  sync.Once
	closeOnce sync.Once
	readErr   error
	closeErr  error
}

func (b *responsesLifecycleBody) Read(p []byte) (int, error) {
	if b.data.Len() > 0 {
		return b.data.Read(p)
	}
	b.readOnce.Do(func() { close(b.waiting) })
	if b.readErr != nil {
		return 0, b.readErr
	}
	<-b.closed
	return 0, b.closeErr
}

func (b *responsesLifecycleBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

type responsesLifecycleWriter struct {
	*httptest.ResponseRecorder
	body              *responsesLifecycleBody
	cancel            context.CancelFunc
	cancelBeforeFlush bool
	waitForCleanup    bool
	failWrite         int
	writeErr          error
	writeFailed       chan struct{}
	flushErr          error
	onFlush           func()
	writes            int
	needle            string
}

func (w *responsesLifecycleWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failWrite {
		if w.writeFailed != nil {
			close(w.writeFailed)
		}
		return 0, w.writeErr
	}
	n, err := w.ResponseRecorder.Write(p)
	if w.cancelBeforeFlush && strings.Contains(w.Body.String(), w.needle) {
		<-w.body.waiting
		w.cancel()
		<-w.body.closed
	}
	return n, err
}

func (w *responsesLifecycleWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
	if !strings.Contains(w.Body.String(), w.needle) || w.body == nil {
		return
	}
	<-w.body.waiting
	if w.cancel != nil {
		w.cancel()
	}
	if w.waitForCleanup {
		<-w.body.closed
	}
}

func (w *responsesLifecycleWriter) FlushError() error {
	return w.flushErr
}

func TestOaiResponsesStreamHandlerCompletionLifecycle(t *testing.T) {
	oldMode, oldTimeout := gin.Mode(), constant.StreamingTimeout
	gin.SetMode(gin.TestMode)
	constant.StreamingTimeout = 1
	t.Cleanup(func() {
		gin.SetMode(oldMode)
		constant.StreamingTimeout = oldTimeout
	})

	for _, tc := range []struct {
		name              string
		event             string
		responseStatus    string
		cancel            bool
		cancelBeforeFlush bool
		closeEOF          bool
		eof               bool
		scannerError      bool
		priorError        bool
		failWrite         int
		failFlush         bool
		wantEnd           relaycommon.StreamEndReason
		wantError         bool
	}{
		{name: "completed without upstream EOF", event: "response.completed", responseStatus: "completed", wantEnd: relaycommon.StreamEndReasonDone},
		{name: "done alias without upstream EOF", event: "response.done", responseStatus: "completed", wantEnd: relaycommon.StreamEndReasonDone},
		{name: "disconnect during terminal flush", event: "response.completed", responseStatus: "completed", cancel: true, wantEnd: relaycommon.StreamEndReasonDone},
		{name: "completion then cancellation and cleanup EOF", event: "response.completed", responseStatus: "completed", cancel: true, closeEOF: true, wantEnd: relaycommon.StreamEndReasonDone},
		{name: "midstream disconnect", event: "response.output_text.delta", cancel: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "midstream disconnect followed by cleanup EOF", event: "response.output_text.delta", cancel: true, closeEOF: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "cancellation before flush", event: "response.completed", responseStatus: "completed", cancel: true, cancelBeforeFlush: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "event write failure", event: "response.completed", responseStatus: "completed", failWrite: 1, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "data write failure", event: "response.completed", responseStatus: "completed", failWrite: 2, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "delimiter write failure", event: "response.completed", responseStatus: "completed", failWrite: 3, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "flush failure", event: "response.completed", responseStatus: "completed", failFlush: true, wantEnd: relaycommon.StreamEndReasonHandlerStop, wantError: true},
		{name: "protocol error before completion", event: "response.completed", responseStatus: "completed", priorError: true, cancel: true, wantEnd: relaycommon.StreamEndReasonClientGone, wantError: true},
		{name: "upstream read failure before handler returns", event: "response.completed", responseStatus: "completed", scannerError: true, wantEnd: relaycommon.StreamEndReasonScannerErr, wantError: true},
		{name: "done with failed response", event: "response.done", responseStatus: "failed", eof: true, wantEnd: relaycommon.StreamEndReasonEOF, wantError: true},
		{name: "done with incomplete response", event: "response.done", responseStatus: "incomplete", eof: true, wantEnd: relaycommon.StreamEndReasonEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"type":%q,"response":{"status":%q,"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12},"output":[{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-data"}]}}`, tc.event, tc.responseStatus)
			if tc.responseStatus == "" {
				payload = `{"type":"response.output_text.delta","delta":"hello"}`
			}
			sse := "data: " + payload + "\n\n"
			if tc.priorError {
				sse = "data: invalid JSON\n\n" + sse
			}
			body := &responsesLifecycleBody{data: strings.NewReader(sse), waiting: make(chan struct{}), closed: make(chan struct{}), closeErr: io.ErrClosedPipe}
			if tc.closeEOF {
				body.closeErr = io.EOF
			}
			if tc.scannerError {
				body.readErr = io.ErrUnexpectedEOF
			}
			t.Cleanup(func() { require.NoError(t, body.Close()) })
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			writer := &responsesLifecycleWriter{
				ResponseRecorder: httptest.NewRecorder(), body: body, needle: payload + "\n\n",
				cancelBeforeFlush: tc.cancelBeforeFlush, waitForCleanup: tc.cancel || tc.scannerError,
				failWrite: tc.failWrite, writeErr: errors.New("downstream write failed"),
			}
			if tc.cancel {
				writer.cancel = cancel
			}
			if tc.failFlush {
				writer.flushErr = writer.writeErr
			}
			var upstream io.ReadCloser = body
			if tc.eof {
				upstream = io.NopCloser(strings.NewReader(sse))
				writer.body = nil
			}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			info := &relaycommon.RelayInfo{
				OriginModelName: "gpt-4o", IsStream: true, DisablePing: true, StartTime: time.Now(),
				RelayFormat: types.RelayFormatOpenAIResponses,
				ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
			}
			info.SetEstimatePromptTokens(7)
			resp := &http.Response{StatusCode: http.StatusOK, Body: upstream, Header: http.Header{"Content-Type": {"text/event-stream"}}}
			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			require.NotNil(t, info.StreamStatus)
			assert.Equal(t, tc.wantEnd, info.StreamStatus.EndReason)
			assert.Equal(t, tc.responseStatus, info.StreamStatus.ResponseOutcome())
			log := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 1, 0, 1).Snapshot()["stream_status"].(map[string]any)
			assert.Equal(t, tc.wantError, log["status"] == "error")
			if tc.responseStatus != "" {
				assert.Equal(t, 7, usage.PromptTokens)
				assert.Equal(t, 5, usage.CompletionTokens)
				assert.Equal(t, 12, usage.TotalTokens)
				require.NotNil(t, info.ResponsesUsageInfo)
				require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
				assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
			}
			if tc.failWrite == 0 {
				assert.Contains(t, writer.Body.String(), payload+"\n\n")
			} else {
				assert.ErrorIs(t, info.StreamStatus.EndError, writer.writeErr)
			}
			if tc.failFlush {
				assert.ErrorIs(t, info.StreamStatus.EndError, writer.flushErr)
			}
			if !tc.eof {
				select {
				case <-body.closed:
				default:
					t.Fatal("upstream body was not closed")
				}
			}
		})
	}
}

func TestResponsesSSERetryStreamBoundaries(t *testing.T) {
	oldRetries, oldTimeout := common.RetryTimes, constant.StreamingTimeout
	common.RetryTimes, constant.StreamingTimeout = 3, 5
	t.Cleanup(func() { common.RetryTimes, constant.StreamingTimeout = oldRetries, oldTimeout })
	t.Setenv("RESPONSES_SSE_RETRY_UNKNOWN", "true")
	const created = `data: {"type":"response.created","response":{"status":"in_progress"}}` + "\n\n"
	const failed = `data: {"type":"response.failed","response":{"status":"failed"}}` + "\n\n"
	// Synthetic SSE, including metadata and comments the scanner skips.
	const notice = ": keepalive\r\n\r\nevent: keepalive\r\ndata: " + `{"sequence_number":3,"type":"keepalive"}` + "\r\n\r\n"
	const bare = `data: {"type":"keepalive"}` + "\n\n"
	const partial = `data: {"type":"response.output_text.delta","delta":"first"}` + "\n\n"
	const ping = `data: {"type":"ping"}` + "\n\n"
	const image = `"image":{"context_compression":"enabled"}`
	initial := func(fields string) string {
		return `data: {"type":"response.created","response":{` + fields + "}}\n\n" + failed
	}
	beforeFailure := func(raw string) string { return "data: " + raw + "\n\n" + failed }
	for _, tc := range []struct {
		name, data, block string
	}{
		{"empty", "", ""}, {"init-only", created, ""}, {"cancelled", created + failed, ""},
		{"uninitialized", failed, "not_initialized"},
		{"cancel-after-failure", failed, "client_cancelled"},
		{"scanner-error", failed, "scanner_error"},
		{"partial-eof", bare + partial, ""},
		{"malformed", "data: broken\n\n" + failed, "invalid_json"},
		{"frame-limit", strings.Repeat(created, 8) + failed, "frame_limit"},
		{"byte-limit", strings.Replace(created, `"status"`, `"id":"`+strings.Repeat("a", 64<<10)+`","status"`, 1) + failed, "byte_limit"},
		{"invalid-stream", "not an SSE field\n\ndata: broken\n\n" + failed, "malformed_sse"},
		{"late-invalid-stream", failed + "bad field\n\n", "malformed_sse"},
		{"earlier-event", `data: {"type":"private-event"}` + "\n\nbad field\n\n" + failed, "unknown_event"},
		{"wire", strings.Repeat(notice, 7) + failed + "data: [DONE]\n\n", ""},
		{"notice-limit", strings.Repeat(ping, 8) + failed, "frame_limit"},
		{"notice-bytes", strings.Replace(notice, "{", "{"+strings.Repeat(" ", (64<<10)-40), 1) + failed, "byte_limit"},
		{"late-notice", failed + ping, "after_failure"},
		{"notice-write", created + notice + failed, ""},
		{"notice-flush", notice + failed, ""},
		{"missing-type", beforeFailure(`{"sequence_number":3}`), "missing_event_type"},
		{"empty-type", beforeFailure(`{"type":""}`), "empty_event_type"},
		{"null-type", beforeFailure(`{"type":null}`), "invalid_event_type"},
		{"numeric-type", beforeFailure(`{"type":3}`), "invalid_event_type"},
		{"wrong-case", beforeFailure(`{"type":"Ping"}`), "unknown_event"},
		{"status-event", beforeFailure(`{"type":"response.waiting","status":"queued"}`), "unknown_event"},
		{"duplicate-type", beforeFailure(`{"type":"private","t\u0079pe":"ping"}`), "invalid_envelope"},
		{"conflicting-type", beforeFailure(`{"type":"ping","Type":"response.created"}`), "invalid_event_type"},
		{"bare-only", bare, ""},
		{"bare-extra", beforeFailure(`{"type":"keepalive","usage":null}`), "invalid_keepalive"},
		{"bare-wrong-case", beforeFailure(`{"type":"keepalive","Sequence_Number":1}`), "invalid_keepalive"},
		{"bare-ambiguous", bare + `data: {"type":"response.failed","response":{}}` + "\n\n", "terminal_status"},
		{"null-sequence", beforeFailure(`{"type":"keepalive","sequence_number":null}`), "invalid_keepalive"},
		{"negative", beforeFailure(`{"type":"keepalive","sequence_number":-1}`), "invalid_keepalive"},
		{"negative-zero", beforeFailure(`{"type":"keepalive","sequence_number":-0}`), "invalid_keepalive"},
		{"sequence-mismatch", beforeFailure(`{"type":"keepalive","sequence_number":1,"Sequence_Number":2}`), "invalid_keepalive"},
		{"decimal", beforeFailure(`{"type":"keepalive","sequence_number":1.0}`), "invalid_keepalive"},
		{"exponent", beforeFailure(`{"type":"keepalive","sequence_number":1e0}`), "invalid_keepalive"},
		{"string", beforeFailure(`{"type":"keepalive","sequence_number":"1"}`), "invalid_keepalive"},
		{"overflow", beforeFailure(`{"type":"keepalive","sequence_number":18446744073709551616}`), "invalid_keepalive"},
		{"duplicate-sequence", beforeFailure(`{"type":"keepalive","sequence_number":-1,"sequence_number":1}`), "invalid_envelope"},
		{"ping-sequence", beforeFailure(`{"type":"response.ping","sequence_number":0}`), "invalid_keepalive"},
		{"ping-null-sequence", beforeFailure(`{"type":"ping","sequence_number":null}`), "invalid_keepalive"},
		{"earlier-malformed", "bad field\n\n" + beforeFailure(`{"type":"ping","sequence_number":"private"}`), "malformed_sse"},
		{"notice-error", beforeFailure(`{"type":"response.heartbeat","error":{}}`), "invalid_keepalive"},
		{"notice-status", beforeFailure(`{"type":"ping","status":"failed"}`), "invalid_keepalive"},
		{"notice-usage", beforeFailure(`{"type":"ping","usage":null}`), "invalid_keepalive"},
		{"notice-tool", beforeFailure(`{"type":"ping","tool_usage":{}}`), "invalid_keepalive"},
		{"notice-output", beforeFailure(`{"type":"keepalive","sequence_number":1,"delta":"text"}`), "invalid_keepalive"},
		{"notice-response", beforeFailure(`{"type":"ping","response":{}}`), "invalid_keepalive"},
		{"nested-type", initial(`"type":"ping"`), "invalid_event_type"},
		{"initial-conflict", beforeFailure(`{"type":"response.created","response":{"status":"queued"},"status":"completed"}`), "initial_status"},
		{"image-level", beforeFailure(`{"type":"response.created","response":{},` + image + `}`), "invalid_image_config"},
		{"image-extra", initial(`"image":{"context_compression":"enabled","extra":null}`), "invalid_image_config"},
		{"image-empty", initial(`"image":{}`), "invalid_image_config"},
		{"image-null", initial(`"image":null`), "invalid_image_config"},
		{"image-value", initial(`"image":{"context_compression":"auto"}`), "invalid_image_config"},
		{"image-type", initial(`"image":{"context_compression":true}`), "invalid_image_config"},
		{"image-duplicate", initial(`"image":{"context_compression":true,"context_compression":"disabled"}`), "invalid_envelope"},
		{"duplicate-response", beforeFailure(`{"type":"response.created","response":{"tool_usage":{}},"response":{` + image + `}}`), "invalid_envelope"},
		{"image-usage", initial(image + `,"usage":{"input_tokens":1}`), "unsafe_usage"},
		{"image-cache", initial(image + `,"prompt_cache_options":{}`), "invalid_cache_options"},
		{"access", initial(`"access_programs":{}`), "access_policy"},
		{"transformations", initial(`"input_transformations":[]`), "reasoning_transformations"},
		{"cache-diagnostics", initial(`"prompt_cache_diagnostics":{}`), "cache_diagnostics"},
		{"unknown-object", initial(`"private":{}`), "unknown_response_object"},
		{"unknown-array", initial(`"private":[]`), "unknown_response_array"},
		{"unknown-null", initial(`"private":null`), "unknown_response_null"},
		{"write-error", created + `data: {"type":"response.output_text.delta","delta":"first"}` + "\n\n" + failed, ""},
		{"ping-error", created + failed, "ping_failed"},
		{"extra-event", failed + created, "after_failure"}, {"duplicate-terminal", failed + failed, "multiple_terminals"},
		{"heartbeat", created + failed + "data: [DONE]\n\n", ""},
		{"id-mismatch", `data: {"type":"response.created","response":{"id":"first"}}` + "\n\n" + strings.Replace(failed, `"status"`, `"id":"second","status"`, 1), "response_id_mismatch"},
		{"invalid-status", `data: {"type":"response.failed","response":{"status":500}}` + "\n\n", "invalid_response_status"},
		{"unknown-terminal", `data: {"type":"response.done","response":{"status":"failed"}}` + "\n\n", "unclassified_event"},
		{"excluded-category", `data: {"type":"response.failed","response":{"status":"failed","error":{"code":"timeout","status":500}}}` + "\n\n", "excluded_category"},
		{"error-field", `data: {"type":"response.failed","response":{"status":"failed","error":{"private":true}}}` + "\n\n", "unknown_error_field"},
		{"event-field", `data: {"type":"response.failed","private":1,"response":{"status":"failed"}}` + "\n\n", "unknown_event_field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &responsesLifecycleWriter{ResponseRecorder: httptest.NewRecorder()}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			switch tc.name {
			case "cancelled":
				cancel()
			case "notice-flush":
				writer.flushErr = io.ErrClosedPipe
			case "write-error", "notice-write":
				writer.failWrite, writer.writeErr = 1, io.ErrClosedPipe
			case "ping-error":
				writer.failWrite, writer.writeErr, writer.writeFailed = 1, io.ErrClosedPipe, make(chan struct{})
				stop := helper.StartStreamKeepAlive(c, time.Millisecond)
				defer stop()
				select {
				case <-writer.writeFailed:
				case <-time.After(time.Second):
					t.Fatal("keepalive did not write")
				}
				stop()
			case "heartbeat":
				require.NoError(t, helper.PingData(c))
			}
			info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, RelayFormat: types.RelayFormatOpenAIResponses,
				ResponsesSSERetry: &relaycommon.ResponsesSSERetry{Attempt: 1, Remaining: 3}}
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.data))}
			switch tc.name {
			case "uninitialized":
				info.ResponsesSSERetry = nil
			case "scanner-error", "partial-eof", "cancel-after-failure":
				body := &responsesLifecycleBody{data: strings.NewReader(tc.data), waiting: make(chan struct{}), closed: make(chan struct{})}
				if tc.name != "cancel-after-failure" {
					body.readErr = io.ErrUnexpectedEOF
				} else {
					go func() {
						<-body.waiting // the scanner has queued the failure
						cancel()
					}()
				}
				resp.Body = body
			}
			observations := 0
			info.VendorToolUsage = func([]byte) map[string]int { observations++; return nil }
			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			assert.Equal(t, tc.name == "heartbeat" || tc.name == "wire", info.ResponsesSSERetry != nil && info.ResponsesSSERetry.Retry)
			if tc.block != "" {
				failures := info.StreamStatus.ResponsesFailures()
				require.Len(t, failures, 1)
				assert.Equal(t, tc.block, failures[0].RetryBlockReason)
				var kind, issue string
				switch tc.name {
				case "bare-extra", "bare-wrong-case":
					kind, issue = "keepalive", "extra_field"
				case "null-sequence":
					kind, issue = "keepalive", "sequence_null"
				case "negative", "negative-zero":
					kind, issue = "keepalive", "sequence_invalid"
				case "sequence-mismatch":
					kind, issue = "keepalive", "sequence_mismatch"
				case "decimal", "exponent", "string", "overflow":
					kind, issue = "keepalive", "decode_failed"
				case "ping-sequence":
					kind, issue = "response.ping", "unexpected_sequence"
				case "ping-null-sequence":
					kind, issue = "ping", "unexpected_sequence"
				case "notice-response":
					kind, issue = "ping", "response_payload"
				case "notice-output":
					kind, issue = "keepalive", "extra_field"
				case "notice-error":
					kind, issue = "response.heartbeat", "extra_field"
				case "notice-status", "notice-usage", "notice-tool":
					kind, issue = "ping", "extra_field"
				}
				assert.Equal(t, kind, failures[0].KeepaliveType)
				assert.Equal(t, issue, failures[0].KeepaliveIssue)
				assert.Empty(t, service.RequestPolicy(c).Events())
			}
			switch tc.name {
			case "partial-eof":
				assert.Equal(t, relaycommon.StreamEndReasonScannerErr, info.StreamStatus.EndReason)
				assert.Equal(t, ": PING\n\nevent: keepalive\n"+bare+"event: response.output_text.delta\n"+partial, writer.Body.String())
				assert.Empty(t, service.RequestPolicy(c).Events())
			case "bare-only":
				assert.Equal(t, ": PING\n\nevent: keepalive\n"+tc.data, writer.Body.String())
				assert.Empty(t, service.RequestPolicy(c).Events())
			case "empty":
				assert.True(t, info.StreamStatus.EndedWithoutEvent())
			case "heartbeat":
				assert.Equal(t, ": PING\n\n", writer.Body.String())
				assert.Nil(t, usage)
			case "wire":
				assert.Equal(t, strings.Repeat(": PING\n\n", 7), writer.Body.String())
				assert.Nil(t, usage)
				assert.Zero(t, observations)
			case "notice-limit":
				assert.Equal(t, strings.Repeat(": PING\n\n", 8)+strings.Repeat("event: ping\n"+ping, 8)+"event: response.failed\n"+failed, writer.Body.String())
				assert.Equal(t, 1, observations)
			case "write-error", "notice-write", "notice-flush":
				assert.True(t, info.StreamStatus.HasErrors())
				assert.Empty(t, service.RequestPolicy(c).Events())
				assert.NotContains(t, writer.Body.String(), "data:")
			case "init-only":
				assert.Contains(t, writer.Body.String(), "event: response.created")
			case "cancelled", "cancel-after-failure":
				assert.Empty(t, writer.Body.String())
			case "unknown-terminal":
				assert.Contains(t, writer.Body.String(), "event: response.done")
			default:
				assert.Contains(t, writer.Body.String(), "event: response.failed")
			}
		})
	}
}

func TestResponsesSSERetryPrefixTimeout(t *testing.T) {
	oldRetries, oldTimeout := common.RetryTimes, constant.StreamingTimeout
	common.RetryTimes, constant.StreamingTimeout = 1, 60
	t.Cleanup(func() { common.RetryTimes, constant.StreamingTimeout = oldRetries, oldTimeout })
	t.Setenv("RESPONSES_SSE_RETRY_UNKNOWN", "true")
	synctest.Test(t, func(t *testing.T) {
		const ping = `data: {"type":"ping"}` + "\n\n"
		const failure = `data: {"type":"response.failed","response":{"status":"failed"}}` + "\n\n"
		body, upstream := io.Pipe()
		defer upstream.Close()
		start := time.Now()
		var flushes []time.Duration
		w := &responsesLifecycleWriter{ResponseRecorder: httptest.NewRecorder(), onFlush: func() {
			flushes = append(flushes, time.Since(start))
		}}
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, RelayFormat: types.RelayFormatOpenAIResponses,
			ResponsesSSERetry: &relaycommon.ResponsesSSERetry{Attempt: 1, Remaining: 1}}
		go func() {
			_, err := OaiResponsesStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: body})
			assert.Nil(t, err)
		}()
		_, err := io.WriteString(upstream, ": comment\n\n")
		require.NoError(t, err)
		<-time.After(10 * time.Second)
		_, err = io.WriteString(upstream, ping)
		require.NoError(t, err)
		<-time.After(29 * time.Second)
		_, err = io.WriteString(upstream, ping)
		require.NoError(t, err)
		<-time.After(2 * time.Second)
		_, err = io.WriteString(upstream, failure)
		require.NoError(t, err)
		require.NoError(t, upstream.Close())
		synctest.Wait()
		assert.False(t, info.ResponsesSSERetry.Retry)
		// Two live comments, both JSON events at the original deadline, then failure.
		assert.Equal(t, []time.Duration{10 * time.Second, 39 * time.Second, 40 * time.Second, 40 * time.Second, 41 * time.Second}, flushes)
		const released = ": PING\n\n: PING\n\n" + "event: ping\n" + ping + "event: ping\n" + ping
		assert.Equal(t, released+"event: response.failed\n"+failure, w.Body.String())
		failures := info.StreamStatus.ResponsesFailures()
		require.Len(t, failures, 1)
		assert.Equal(t, "prefix_timeout", failures[0].RetryBlockReason)
	})
}

func TestResponsesSSERetryCacheOptions(t *testing.T) {
	oldRetries, oldTimeout := common.RetryTimes, constant.StreamingTimeout
	common.RetryTimes, constant.StreamingTimeout = 1, 5
	t.Cleanup(func() { common.RetryTimes, constant.StreamingTimeout = oldRetries, oldTimeout })
	t.Setenv("RESPONSES_SSE_RETRY_UNKNOWN", "true")
	const valid = `{"mode":"explicit","ttl":"30m"}`
	for _, tc := range []struct {
		name, value string
		retry       bool
	}{
		{"required-only", valid, true}, {"nullable", "null", true},
		{"wrong-level", valid, false}, {"array", "[]", false},
		{"missing-mode", `{"ttl":"30m"}`, false}, {"missing-ttl", `{"mode":"implicit"}`, false},
		{"bad-mode", `{"mode":"auto","ttl":"12h"}`, false}, {"bad-ttl", `{"mode":"explicit","ttl":"24h"}`, false},
		{"wrong-type", `{"mode":{},"ttl":"12h"}`, false},
		{"bad-id", `{"mode":"implicit","ttl":"12h","comparison_response_id":1}`, false},
		{"extra-field", `{"mode":"implicit","ttl":"12h","extra":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := `{"type":"response.failed","response":{"status":"failed","prompt_cache_options":` + tc.value + `}}`
			if tc.name == "wrong-level" {
				data = `{"type":"response.failed","response":{"status":"failed"},"prompt_cache_options":` + tc.value + `}`
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, RelayFormat: types.RelayFormatOpenAIResponses,
				ResponsesSSERetry: &relaycommon.ResponsesSSERetry{Attempt: 1, Remaining: 1}}
			observations := 0
			info.VendorToolUsage = func([]byte) map[string]int { observations++; return nil }
			resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data: " + data + "\n\n"))}
			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			assert.Equal(t, tc.retry, info.ResponsesSSERetry.Retry)
			failures := info.StreamStatus.ResponsesFailures()
			require.Len(t, failures, 1)
			if tc.retry {
				assert.Empty(t, failures[0].RetryBlockReason)
				assert.Empty(t, w.Body.String())
				assert.Zero(t, observations)
				assert.Nil(t, usage)
			} else {
				assert.Equal(t, "invalid_cache_options", failures[0].RetryBlockReason)
				assert.Equal(t, "event: response.failed\ndata: "+data+"\n\n", w.Body.String())
				assert.Equal(t, 1, observations)
				require.NotNil(t, usage)
				assert.Zero(t, usage.TotalTokens)
			}
		})
	}
}

func TestOaiResponsesHandlerCountsOutputCallsNotDeclarations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	operation_setting.SetToolPriceForTest("priced_fn", 5.0)
	t.Cleanup(func() {
		operation_setting.DeleteToolPriceForTest("priced_fn")
	})

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallFunctionCall, Name: "priced_fn"},
			{Type: dto.BuildInCallFunctionCall, Name: "unpriced_fn"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	usage, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, "priced_fn")
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools["priced_fn"].CallCount)
	assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "unpriced_fn")
}

func TestOaiResponsesHandlerDeclaredToolsWithoutOutputCountZero(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: "message", Role: "assistant"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
}

func TestOaiResponsesHandlerCountsCompletedImageGenerationOutputs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_2",
				Status: "completed",
				Result: "base64-b",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_empty",
				Status: "completed",
				Result: "",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "gpt-5.1"}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
	assert.False(t, c.GetBool("image_generation_call"))
}

func TestOaiResponsesHandlerCountsImageGenerationOnIncompleteStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"incomplete"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolImageGeneration: {ToolName: dto.BuildInToolImageGeneration, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func runResponsesImageBillingStream(t *testing.T, events ...string) *relaycommon.RelayInfo {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: ")
		body.WriteString(event)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-image-billing-test")
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		DisablePing:     true,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.1",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body.String())),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, info.ResponsesUsageInfo)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	return info
}

func TestOaiResponsesStreamHandlerDeduplicatesCompletedImageOutput(t *testing.T) {
	item := `{"type":"image_generation_call","id":"img_1","call_id":"call_1","status":"completed","result":"base64-a"}`
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+item+`],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerCountsImageOutputOnIncomplete(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerDoesNotCountPartialImageEvent(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.image_generation_call.partial_image","output_index":0,"partial_image_b64":"partial-bytes"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
	)

	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

// The 12h cache-write split reaches billing from JSON, stream and compaction
// responses. The usage is the OpenAI prompt caching guide example.
func TestOaiResponsesHandlersKeepCacheWriteTTLSplit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	const usage = `"usage":{"input_tokens":12000,"output_tokens":0,"total_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}}`
	const response = `{"id":"resp_1","object":"response","model":"gpt-6-astra","status":"completed","output":[],` + usage + `}`
	for _, tt := range []struct {
		name, contentType, body string
	}{
		{"json", "application/json", response},
		{"stream", "text/event-stream", `data: {"type":"response.completed","response":` + response + "}\n\ndata: [DONE]\n\n"},
		{"compaction", "application/json", `{"id":"cmp_1","object":"response.compaction","output":[],` + usage + `}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatOpenAIResponses,
				OriginModelName: "gpt-6-astra",
				IsStream:        tt.name == "stream",
				DisablePing:     true,
				ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-6-astra"},
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
			}
			var usage *dto.Usage
			var apiErr *types.NewAPIError
			switch tt.name {
			case "json":
				usage, apiErr = OaiResponsesHandler(c, info, resp)
			case "stream":
				usage, apiErr = OaiResponsesStreamHandler(c, info, resp)
			default:
				usage, apiErr = OaiResponsesCompactionHandler(c, resp)
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 12000, usage.PromptTokens)
			assert.Equal(t, 4000, usage.PromptTokensDetails.CachedTokens)
			assert.Equal(t, 7000, usage.PromptTokensDetails.CacheCreationTokensTotal())
			assert.Equal(t, 4000, usage.PromptTokensDetails.CacheWrite12hTokens())
		})
	}
}

func TestOaiResponsesHandlerRewritesSGLangCreatedAtToInt(t *testing.T) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeSGLang},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","object":"response","created_at":1786588600.0,"status":"completed","output":[]}`)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `"created_at":1786588600`)
	assert.NotContains(t, w.Body.String(), `1786588600.0`)
}

func TestOaiResponsesStreamHandlerRewritesSGLangCreatedAtToInt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "sglang-created-at-test")

	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeSGLang,
			UpstreamModelName: "served-model",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"created_at\":1.7865886E9,\"status\":\"completed\",\"output\":[]}}\n\n" +
				"data: [DONE]\n\n",
		)),
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `"created_at":1786588600`)
	assert.NotContains(t, w.Body.String(), `1.7865886E9`)
	assert.NotContains(t, w.Body.String(), `1786588600.0`)
}

func TestOaiResponsesStreamHandlerKeepsNonSGLangCreatedAt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "openai-created-at-test")

	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeOpenAI, UpstreamModelName: "gpt-test"},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"created_at\":1786588600.0,\"status\":\"completed\",\"output\":[]}}\n\n" +
				"data: [DONE]\n\n",
		)),
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Contains(t, w.Body.String(), `1786588600.0`)
}

// A converted hosted web search reaches Azure and Xinference Chat Completions
// as web_search_options, like OpenAI; the upstream decides whether it applies.
// Azure Responses bills web search by tool_usage.web_search.num_requests (Bing
// transactions) under bing_web_search, and the explicit zeros silence the
// web_search_call items, which leaves one surcharge row.
func TestAzureHostedWebSearch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	t.Run("Claude to Chat", func(t *testing.T) {
		const body = `{"model":"gpt-5.1","max_tokens":64,"messages":[{"role":"user","content":"Weather?"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`
		for _, channelType := range []int{constant.ChannelTypeAzure, constant.ChannelTypeXinference, constant.ChannelTypeOpenAI} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatClaude,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: channelType, UpstreamModelName: "gpt-5.1"},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			var request dto.ClaudeRequest
			require.NoError(t, common.UnmarshalJsonStr(body, &request))
			converted, err := adaptor.ConvertClaudeRequest(c, info, &request)
			require.NoError(t, err)
			wire, err := common.Marshal(converted)
			require.NoError(t, err)
			assert.True(t, strings.Contains(string(wire), `"web_search_options"`), channelType)
			var codes []string
			for _, diagnostic := range info.ConversionDiagnostics() {
				codes = append(codes, diagnostic.Code)
			}
			assert.False(t, slices.Contains(codes, "hosted_web_search_omitted"), channelType)
		}
	})

	const searchCall = `{"type":"web_search_call","status":"completed","action":{"type":"search","query":"go"}}`
	const usage = `"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13},"tool_usage":{"web_search":{"num_requests":5}}`
	output := strings.Repeat(searchCall+",", 3) + `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Go 1.25"}]}`
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "json",
			contentType: "application/json",
			body:        `{"id":"resp_1","object":"response","model":"gpt-5.1","status":"completed","output":[` + output + `],` + usage + `}`,
		},
		{
			name:        "stream",
			contentType: "text/event-stream",
			body: strings.Repeat(`data: {"type":"response.output_item.done","output_index":0,"item":`+searchCall+"}\n\n", 3) +
				`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-5.1","status":"completed","output":[` + output + `],` + usage + "}}\n\ndata: [DONE]\n\n",
		},
	}
	for _, tt := range tests {
		t.Run("Responses "+tt.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				RelayMode:       relayconstant.RelayModeResponses,
				RelayFormat:     types.RelayFormatOpenAIResponses,
				OriginModelName: "gpt-5.1",
				IsStream:        tt.name == "stream",
				DisablePing:     true,
				ChannelMeta:     &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAzure, UpstreamModelName: "gpt-5.1"},
			}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(tt.body)),
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
			}
			var apiErr *types.NewAPIError
			if info.IsStream {
				_, apiErr = OaiResponsesStreamHandler(c, info, resp)
			} else {
				_, apiErr = OaiResponsesHandler(c, info, resp)
			}
			require.Nil(t, apiErr)
			billed := map[string]int{}
			for name, tool := range info.ResponsesUsageInfo.BuiltInTools {
				if tool.CallCount > 0 {
					billed[name] = tool.CallCount
				}
			}
			assert.Equal(t, map[string]int{"bing_web_search": 5}, billed)
		})
	}
}
