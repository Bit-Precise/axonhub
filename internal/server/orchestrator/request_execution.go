package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/pkg/xcontext"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/modelname"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer/mistral"
)

// Precompiled regex patterns for sanitizeResponseBody to avoid recompiling on each call.
var (
	tokenRegex       = regexp.MustCompile(`(?i)(bearer[\s:=]+)[a-zA-Z0-9_\-\.]+`)
	apiKeyRegex      = regexp.MustCompile(`(api[keyK]ey|API[keyK]ey)["']?\s*[:=]\s*["']?([a-zA-Z0-9_\-\.]{8,})["']?`)
	secretFieldRegex = regexp.MustCompile(`(?i)("(?:authorization|api[_-]?key|access[_-]?token|refresh[_-]?token|cookie|encrypted_content)"\s*:\s*")[^"]*(")`)
	emailRegex       = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
)

// sanitizeResponseBody redacts obvious secrets and truncates the body for safe logging.
func sanitizeResponseBody(body []byte, maxLen int) []byte {
	if len(body) == 0 {
		return body
	}

	str := string(body)

	// Redact bearer tokens (case-insensitive), preserving the bearer prefix
	str = tokenRegex.ReplaceAllString(str, "${1}[REDACTED]")

	// Redact API keys (common patterns)
	str = apiKeyRegex.ReplaceAllString(str, "$1=[REDACTED]")

	// Redact common JSON credential fields, including account-bound encrypted
	// reasoning blobs that should never be copied into application logs.
	str = secretFieldRegex.ReplaceAllString(str, "${1}[REDACTED]${2}")

	// Redact email addresses
	str = emailRegex.ReplaceAllString(str, "[EMAIL REDACTED]")

	// Truncate if too long
	if len(str) > maxLen {
		str = str[:maxLen] + "..."
	}

	return []byte(str)
}

// persistRequestExecutionMiddleware ensures a request execution exists and handles error updates.
type persistRequestExecutionMiddleware struct {
	pipeline.DummyMiddleware

	outbound *PersistentOutboundTransformer

	rawResponse    *httpclient.Response
	headerObserver *executionHeaderObserver
}

// executionHeaderObserver keeps the upstream response headers of one execution in
// memory. The execution's terminal update writes them, so reading the response body
// does not wait for a database write when the headers arrive.
type executionHeaderObserver struct {
	executionID int
	observed    atomic.Bool
	headers     atomic.Pointer[http.Header]
}

func (o *executionHeaderObserver) observe(_ context.Context, headers http.Header) {
	o.observed.Store(true)
	cloned := headers.Clone()
	o.headers.Store(&cloned)
}

func (o *executionHeaderObserver) load() http.Header {
	if headers := o.headers.Load(); headers != nil {
		return *headers
	}
	return nil
}

// executionResponseHeaders returns the upstream response headers observed for executionID.
func (s *PersistenceState) executionResponseHeaders(executionID int) http.Header {
	if s == nil || s.ExecutionHeaders == nil || s.ExecutionHeaders.executionID != executionID {
		return nil
	}
	return s.ExecutionHeaders.load()
}

func persistRequestExecution(outbound *PersistentOutboundTransformer) pipeline.Middleware {
	return &persistRequestExecutionMiddleware{
		outbound: outbound,
	}
}

func (m *persistRequestExecutionMiddleware) Name() string {
	return "persist-request-execution"
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawRequest(ctx context.Context, request *httpclient.Request) (*httpclient.Request, error) {
	// This middleware is reused across attempts. Response metadata belongs only
	// to the execution created for this outbound request.
	m.rawResponse = nil

	state := m.outbound.state
	if state == nil {
		return request, nil
	}
	if state.RequestExec != nil {
		if m.headerObserver != nil {
			m.headerObserver.observed.Store(false)
			request.OnResponseHeaders = m.headerObserver.observe
		}
		return request, nil
	}

	channel := m.outbound.GetCurrentChannel()
	if channel == nil {
		return request, nil
	}

	// Prefer the API format of the actual outbound request: transformers may emit
	// multiple formats (e.g. OpenAI outbound also builds audio speech/transcription
	// requests) while APIFormat() only reports the primary one.
	format := m.outbound.APIFormat()
	if request.APIFormat != "" {
		format = llm.APIFormat(request.APIFormat)
	}
	// Keep the channel model used for routing and pricing. Provider transforms
	// and body overrides may change the model in the final HTTP request.
	candidate := state.ChannelModelsCandidates[state.CurrentCandidateIndex]
	entry := candidate.Models[state.CurrentModelIndex]

	requestExec, err := state.RequestService.CreateRequestExecution(
		ctx,
		channel,
		entry.ActualModel,
		state.Request,
		*request,
		format,
		state.PassThroughApplied,
	)
	if err != nil {
		return nil, err
	}

	// The request's terminal update persists the selected channel.
	if state.Request != nil && state.Request.ChannelID != channel.ID {
		state.RequestService.AssignRequestChannel(ctx, state.Request, channel.ID)
	}

	state.RequestExec = requestExec
	m.headerObserver = &executionHeaderObserver{executionID: requestExec.ID}
	state.ExecutionHeaders = m.headerObserver
	request.OnResponseHeaders = m.headerObserver.observe

	return request, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawResponse(ctx context.Context, response *httpclient.Response) (*httpclient.Response, error) {
	m.rawResponse = response
	if response != nil && m.headerObserver != nil && !m.headerObserver.observed.Load() {
		m.headerObserver.observe(ctx, response.Headers)
	}
	return response, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundLlmResponse(ctx context.Context, llmResp *llm.Response) (*llm.Response, error) {
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		return llmResp, nil
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Build latency metrics from performance record
	var metrics *biz.LatencyMetrics

	if state.Perf != nil && !state.Perf.StartTime.IsZero() {
		var (
			firstTokenLatencyMs int64
			requestLatencyMs    int64
		)

		if state.Perf.RequestCompleted && !state.Perf.EndTime.IsZero() {
			firstTokenLatencyMs, requestLatencyMs, _ = state.Perf.Calculate()
		} else {
			requestLatencyMs = time.Since(state.Perf.StartTime).Milliseconds()
			if state.Perf.Stream && state.Perf.FirstTokenTime != nil {
				firstTokenLatencyMs = state.Perf.FirstTokenTime.Sub(state.Perf.StartTime).Milliseconds()
			}

			requestLatencyMs = biz.ClampLatency(requestLatencyMs)
			firstTokenLatencyMs = biz.ClampLatency(firstTokenLatencyMs)
		}

		metrics = &biz.LatencyMetrics{
			LatencyMs: &requestLatencyMs,
		}
		if state.Perf.Stream && state.Perf.FirstTokenTime != nil {
			metrics.FirstTokenLatencyMs = &firstTokenLatencyMs
		}

		if state.Perf.Stream {
			reasoningDurationMs := state.Perf.CalculateReasoningDurationMs()
			if reasoningDurationMs > 0 {
				metrics.ReasoningDurationMs = &reasoningDurationMs
			}
		}
	}

	// Audio responses (binary TTS / non-JSON STT) must be converted to JSON-safe payloads
	// before persisting into the JSON response_body column.
	respBody := audioSafeResponseBody(llmResp.RequestType, m.rawResponse.Headers.Get("Content-Type"), m.rawResponse.Body)

	err := state.RequestService.UpdateRequestExecutionFinalized(
		persistCtx,
		state.RequestExec,
		requestexecution.StatusCompleted,
		"",
		llmResp.ID,
		respBody,
		metrics,
		modelname.FromResponse(m.rawResponse, llm.APIFormat(state.RequestExec.Format)),
		state.executionResponseHeaders(state.RequestExec.ID),
	)
	if err != nil {
		log.Warn(persistCtx, "Failed to update request execution status to completed", log.Cause(err))
	}

	return llmResp, nil
}

func (m *persistRequestExecutionMiddleware) OnOutboundRawError(ctx context.Context, err error) {
	// Unlike queue/RPM rejection, plugin overload precedes this middleware's
	// request callback, so this attempt has no execution to update.
	if isPluginOverloaded(err) {
		return
	}
	// Update request execution with the real error message when request fails
	state := m.outbound.state
	if state == nil || state.RequestExec == nil {
		publishRequestAttemptFailed(ctx, state, err)
		return
	}

	// Log error with channel information for better debugging
	channel := m.outbound.GetCurrentChannel()
	if channel != nil {
		logFields := []log.Field{
			log.Cause(err),
			log.Int("channel_id", channel.ID),
			log.String("channel_name", channel.Name),
		}
		if modelID := m.outbound.GetCurrentModelID(); modelID != "" {
			logFields = append(logFields, log.String("model_id", modelID))
		}
		logFields = appendUpstreamErrorDiagnostics(logFields, err)

		log.Warn(ctx, "request process failed", logFields...)
	}

	// Use context without cancellation to ensure persistence even if client canceled
	persistCtx, cancel := xcontext.DetachWithTimeout(ctx, 10*time.Second)
	defer cancel()

	failure := ClassifyUpstreamTransportError(err)

	updateErr := state.RequestService.UpdateRequestExecutionStatusWithMetrics(
		persistCtx,
		state.RequestExec,
		requestexecution.StatusFailed,
		ExtractErrorMessage(failure),
		ExtractErrorInfo(failure),
		nil,
		modelname.FromResponse(m.rawResponse, llm.APIFormat(state.RequestExec.Format)),
		state.executionResponseHeaders(state.RequestExec.ID),
	)
	if updateErr != nil {
		log.Warn(persistCtx, "Failed to update request execution status to failed", log.Cause(updateErr))
	}
	if httpErr, ok := xerrors.As[*httpclient.Error](diagnosticError(failure)); ok && httpErr != nil {
		if m.headerObserver != nil && !m.headerObserver.observed.Load() {
			m.headerObserver.observe(persistCtx, httpErr.Headers)
		}
	}

	publishRequestAttemptFailed(ctx, state, err)
}

// ExtractErrorInfo extracts HTTP status code and sanitized response body from error.
func ExtractErrorInfo(err error) *biz.ExecutionErrorInfo {
	httpErr, ok := xerrors.As[*httpclient.Error](diagnosticError(err))
	if ok && httpErr != nil {
		return &biz.ExecutionErrorInfo{
			StatusCode: &httpErr.StatusCode,
		}
	}

	var responseErr *llm.ResponseError
	if errors.As(err, &responseErr) && responseErr != nil && responseErr.StatusCode != 0 {
		return &biz.ExecutionErrorInfo{
			StatusCode: &responseErr.StatusCode,
		}
	}

	return nil
}

// ExtractErrorMessage extracts HTTP error message from error.
func ExtractErrorMessage(err error) string {
	if err == nil {
		return ""
	}

	// HTTP errors are transformed before the pipeline returns to the
	// orchestrator. Prefer the retained provider error so its response body is
	// still available for persistence and diagnostics.
	diagnosticErr := diagnosticError(err)
	if httpErr, ok := xerrors.As[*httpclient.Error](diagnosticErr); ok {
		return extractHTTPErrorMessage(httpErr)
	}

	var responseErr *llm.ResponseError
	if errors.As(err, &responseErr) && responseErr != nil {
		// Persist the structured provider message without the synthetic status,
		// code, and type decorations added by ResponseError.Error(). Those fields
		// remain available in the structured error info and diagnostic logs.
		message := strings.TrimSpace(responseErr.Detail.Message)
		if message == "" {
			message = strings.TrimSpace(responseErr.Error())
		}
		if len(responseErr.RawBody) > 0 {
			raw := strings.TrimSpace(string(sanitizeResponseBody(responseErr.RawBody, errorMatchBodyLimit)))
			if raw != "" && !strings.Contains(message, raw) {
				if message == "" || message == "upstream response error" {
					return raw
				}

				return message + "; upstream_event: " + raw
			}
		}
		if message != "" {
			return message
		}
	}

	message := strings.TrimSpace(err.Error())
	if message != "" {
		return message
	}

	return "upstream error (no diagnostic message)"
}

func extractHTTPErrorMessage(httpErr *httpclient.Error) string {
	if httpErr == nil {
		return "upstream HTTP error"
	}

	// Anthropic && OpenAI error format.
	message := gjson.GetBytes(httpErr.Body, "error.message")
	if message.Exists() && message.Type == gjson.String && strings.TrimSpace(message.String()) != "" {
		return message.String()
	}

	// Other compatible error format.
	// Try errors.0.message first, then fall back to errors.message
	message1 := gjson.GetBytes(httpErr.Body, "errors.0.message")
	message2 := gjson.GetBytes(httpErr.Body, "errors.message")

	if message1.Exists() && message1.Type == gjson.String && strings.TrimSpace(message1.String()) != "" {
		return message1.String()
	}

	if message2.Exists() && message2.Type == gjson.String && strings.TrimSpace(message2.String()) != "" {
		return message2.String()
	}

	if msg := mistral.ErrorMessage(httpErr.Body); msg != "" {
		return msg
	}

	// Unknown response bodies are kept in diagnostics. Persist a status summary
	// with the query and fragment removed from the upstream URL.
	if httpErr.Method != "" && httpErr.URL != "" && httpErr.Status != "" {
		summary := *httpErr
		summary.URL = sanitizeUpstreamURL(summary.URL)
		return summary.Error()
	}

	if status := strings.TrimSpace(httpErr.Status); status != "" {
		return fmt.Sprintf("upstream HTTP error: %s", status)
	}

	if httpErr.StatusCode != 0 {
		return fmt.Sprintf("upstream HTTP error: status %d", httpErr.StatusCode)
	}

	return "upstream HTTP error"
}

// diagnosticError returns the provider-facing error retained by the pipeline,
// if any. The public error remains transformed so upstream-error redaction and
// retry classification keep their existing behavior.
func diagnosticError(err error) error {
	if rawErr := pipeline.RawError(err); rawErr != nil {
		return rawErr
	}

	return err
}

// appendUpstreamErrorDiagnostics adds bounded, sanitized provider details to
// the request failure log. Keep this separate from Error() so public API
// responses can still hide provider details according to policy.
func appendUpstreamErrorDiagnostics(fields []log.Field, err error) []log.Field {
	if err == nil {
		return fields
	}

	providerErr := diagnosticError(err)
	fields = append(fields,
		log.String("error_type", fmt.Sprintf("%T", providerErr)),
	)

	if httpErr, ok := xerrors.As[*httpclient.Error](providerErr); ok && httpErr != nil {
		fields = append(fields,
			log.Int("upstream_status_code", httpErr.StatusCode),
			log.String("upstream_status", httpErr.Status),
			log.String("upstream_url", sanitizeUpstreamURL(httpErr.URL)),
		)
		if body := sanitizeResponseBody(httpErr.Body, errorMatchBodyLimit); len(body) > 0 {
			// Keep the historical field name for existing log queries and add an
			// explicit upstream-prefixed alias for new consumers.
			fields = append(fields,
				log.ByteString("response_body", body),
				log.ByteString("upstream_response_body", body),
			)
		}
	}

	var responseErr *llm.ResponseError
	if errors.As(err, &responseErr) && responseErr != nil {
		fields = append(fields,
			log.Int("upstream_error_status_code", responseErr.StatusCode),
			log.String("upstream_error_code", responseErr.Detail.Code),
			log.String("upstream_error_type", responseErr.Detail.Type),
			log.ByteString("upstream_error_message", sanitizeResponseBody([]byte(responseErr.Detail.Message), errorMatchBodyLimit)),
			log.String("upstream_error_request_id", responseErr.Detail.RequestID),
		)
		if responseErr.RawEventType != "" {
			fields = append(fields, log.String("upstream_event_type", responseErr.RawEventType))
		}
		if body := sanitizeResponseBody(responseErr.RawBody, errorMatchBodyLimit); len(body) > 0 {
			fields = append(fields, log.ByteString("upstream_event_body", body))
		}
	}

	return fields
}

func sanitizeUpstreamURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}

	// Request URLs may contain provider API keys in query parameters. Keep the
	// host/path useful for diagnosis while dropping the query and fragment.
	if idx := strings.IndexByte(rawURL, '?'); idx >= 0 {
		rawURL = rawURL[:idx]
	}
	if idx := strings.IndexByte(rawURL, '#'); idx >= 0 {
		rawURL = rawURL[:idx]
	}

	return rawURL
}
