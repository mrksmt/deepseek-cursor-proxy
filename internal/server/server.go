package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	echo_otel "github.com/labstack/echo-opentelemetry"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/config"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/models"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/otel_ctx"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/store"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/streaming"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/transform"
	"github.com/mrksmt/deepseek-cursor-proxy/internal/tunnel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	otel_trace "go.opentelemetry.io/otel/trace"
)

const serverVersion = "DeepSeekGoProxy/0.1"

// httpError wraps an HTTP status code with a message for centralized response writing.
type httpError struct {
	Code    int
	Message string
}

func (e *httpError) Error() string { return e.Message }

// writeError writes a JSON error response from an *httpError and logs the rejection.
func writeError(c *echo.Context, err error) error {
	var he *httpError
	if !errors.As(err, &he) {
		he = &httpError{Code: http.StatusInternalServerError, Message: err.Error()}
	}
	log.Printf("rejected request status=%d reason=%s", he.Code, he.Message)
	return c.JSON(he.Code, models.ErrorResponse{
		Error: models.ErrorDetail{Message: he.Message},
	})
}

// ProxyServer wraps the Echo server with proxy-specific state.
type ProxyServer struct {
	echo           *echo.Echo
	httpServer     *http.Server
	cfg            *config.Config
	reasoningStore *store.ReasoningStore
	ngrokTunnel    *tunnel.NgrokTunnel
	httpClient     *http.Client
	circuitBreaker circuitBreaker

	// retryBaseDelay is the first backoff step between upstream retries.
	retryBaseDelay time.Duration
}

// NewProxyServer creates a new proxy server.
func NewProxyServer(
	cfg *config.Config,
	rs *store.ReasoningStore,
) *ProxyServer {

	s := &ProxyServer{
		cfg:            cfg,
		reasoningStore: rs,
		httpClient:     newUpstreamClient(requestTimeout(cfg)),
		retryBaseDelay: time.Second,
	}

	e := echo.New()

	// e.Use(middleware.Recover())
	e.Use(echo_otel.NewMiddleware("deepseek-cursor-proxy"))
	e.Use(injectTracerMiddleware())

	if cfg.CORS {
		e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
			AllowOrigins:     []string{"*"},
			AllowMethods:     []string{http.MethodGet, http.MethodPost, http.MethodOptions},
			AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization"},
			ExposeHeaders:    []string{"Content-Length"},
			AllowCredentials: true,
		}))
	}

	e.GET("/healthz", s.handleHealth)
	e.GET("/v1/healthz", s.handleHealth)
	e.GET("/models", s.handleModels)
	e.GET("/v1/models", s.handleModels)
	chatGroup := e.Group("")
	chatGroup.Use(concurrencyLimiter(cfg.MaxConcurrentRequests))
	chatGroup.POST("/v1/chat/completions", s.handleChatCompletions)
	chatGroup.POST("/chat/completions", s.handleChatCompletions)

	s.echo = e
	s.httpServer = &http.Server{
		Addr:         fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:      e,
		ReadTimeout:  0,
		WriteTimeout: 0,
	}
	return s
}

// Start starts the HTTP server.
func (s *ProxyServer) Start(
	host string,
	port int,
) error {
	return s.httpServer.ListenAndServe()
}

// Shutdown gracefully shuts down all server components in order:
// 1. HTTP server (drains in-flight requests)
// 2. Ngrok tunnel
// 3. Reasoning store (flushes SQLite batch)
func (s *ProxyServer) Shutdown(ctx context.Context) error {
	// 1. Stop accepting new requests, drain in-flight
	var firstErr error
	if err := s.httpServer.Shutdown(ctx); err != nil {
		firstErr = fmt.Errorf("http shutdown: %w", err)
	}

	// 2. Stop ngrok tunnel
	if s.ngrokTunnel != nil {
		s.ngrokTunnel.Stop()
	}

	// 3. Close reasoning store
	if s.reasoningStore != nil {
		if err := s.reasoningStore.Close(ctx); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("store close: %w", err)
		}
	}

	return firstErr
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (s *ProxyServer) handleHealth(c *echo.Context) error {
	return c.JSON(http.StatusOK, models.HealthResponse{Ok: true})
}

func (s *ProxyServer) handleModels(c *echo.Context) error {

	created := time.Now().Unix()

	// Base model IDs (the configured fallback plus the announced list).
	baseIDs := make([]string, 0, len(models.ModelsList)+1)
	baseIDs = append(baseIDs, s.cfg.UpstreamModel)
	for _, m := range models.ModelsList {
		if m != s.cfg.UpstreamModel {
			baseIDs = append(baseIDs, m)
		}
	}

	// Each base model is also announced with a reasoning effort suffix, a
	// :nothink toggle and/or a numeric history cap (e.g. deepseek-flash:max,
	// deepseek-flash:nothink, deepseek-flash:low:nothink:120) so all can be
	// picked from Cursor's dropdown without editing config.
	modelIDs := make([]string, 0, len(baseIDs)*(1+len(models.ReasoningEffortLevels))*2*3)
	for _, id := range baseIDs {
		modelIDs = append(modelIDs, id)
		for _, effort := range models.ReasoningEffortLevels {
			modelIDs = append(modelIDs, fmt.Sprintf("%s:%s", id, effort))
		}
		modelIDs = append(modelIDs, fmt.Sprintf("%s:nothink", id))
		for _, effort := range models.ReasoningEffortLevels {
			modelIDs = append(modelIDs, fmt.Sprintf("%s:%s:nothink", id, effort))
		}
		for _, maxMessages := range models.MaxMessagesLevels {
			modelIDs = append(modelIDs, fmt.Sprintf("%s:mm%d", id, maxMessages))
			modelIDs = append(modelIDs, fmt.Sprintf("%s:low:mm%d", id, maxMessages))
			modelIDs = append(modelIDs, fmt.Sprintf("%s:mm%d:nothink", id, maxMessages))
			modelIDs = append(modelIDs, fmt.Sprintf("%s:low:mm%d:nothink", id, maxMessages))
		}
	}

	data := make([]models.Model, 0, len(modelIDs))
	for _, id := range modelIDs {
		data = append(data, models.Model{
			ID:      id,
			Object:  "model",
			Created: created,
			OwnedBy: "deepseek",
		})
	}
	return c.JSON(http.StatusOK, models.ModelsResponse{Object: "list", Data: data})
}

func (s *ProxyServer) handleChatCompletions(c *echo.Context) (err error) {

	ctx := c.Request().Context()
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "handleChatCompletions")
	defer span.End()

	// Catch panics so they are recorded on the span.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			log.Printf("recovered panic in handleChatCompletions: %v", r)
			span.RecordError(fmt.Errorf("%v", r))
			span.SetStatus(codes.Error, fmt.Sprintf("%v", r))
		}
	}()

	token, err := s.checkAuthorization(c.Request().Header)
	if err != nil {
		return writeError(c, err)
	}

	payload, err := s.readAndParseBody(ctx, c.Request())
	if err != nil {
		return writeError(c, err)
	}

	clientModel, _ := payload["model"].(string)
	if err := transform.CheckClientModel(clientModel); err != nil {
		log.Printf("rejected request status=400 reason=%v", err)
		return writeError(c, &httpError{Code: http.StatusBadRequest, Message: err.Error()})
	}

	prepared, err := s.prepareUpstream(ctx, payload, token)
	if err != nil {
		return writeError(c, err)
	}

	// upCtx is cancelled by the idle watchdog when the upstream goes silent.
	upCtx, cancelUpstream := context.WithCancel(ctx)
	defer cancelUpstream()

	upReq, upstreamBody, isStream, err := s.buildUpstreamRequest(upCtx, c.Request(), prepared, token)
	if err != nil {
		return writeError(c, err)
	}

	span.AddEvent("upstream.request", otel_trace.WithAttributes(
		attribute.Bool("stream", isStream),
		attribute.Int("body_size", len(upstreamBody)),
	))

	upResp, err := s.doUpstream(ctx, upReq, upstreamBody, prepared.UpstreamModel, prepared.UpstreamEffort)
	if err != nil {
		return writeError(c, err)
	}
	if upResp == nil {
		return writeError(c, &httpError{
			Code:    http.StatusBadGateway,
			Message: "Upstream returned nil response",
		})
	}
	upResp.Body = newIdleTimeoutBody(upResp.Body, requestTimeout(s.cfg), cancelUpstream)
	defer upResp.Body.Close()

	if upResp.StatusCode >= 400 {
		s.handleUpstreamError(ctx, c.Response(), upResp)
		return nil
	}

	result := s.proxyResponse(ctx, c.Response(), upResp, prepared, isStream)

	span.SetAttributes(
		attribute.String("upstream_model", prepared.UpstreamModel),
		attribute.String("upstream_reasoning_effort", prepared.UpstreamEffort),
		attribute.String("requested_reasoning_effort", prepared.RequestedEffort),
		attribute.String("original_model", prepared.OriginalModel),
		attribute.String("thinking", prepared.UpstreamThinking),
	)
	if result.usage != nil {
		usageAttrs := []attribute.KeyValue{
			attribute.Int("prompt", result.usage.PromptTokens),
			attribute.Int("completion", result.usage.CompletionTokens),
			attribute.Int("total", result.usage.TotalTokens),
			attribute.Int("prompt_cache_hit", result.usage.PromptCacheHitTokens),
			attribute.Int("prompt_cache_miss", result.usage.PromptCacheMissTokens),
		}
		if result.usage.CompletionTokensDetails != nil {
			usageAttrs = append(usageAttrs, attribute.Int("reasoning", result.usage.CompletionTokensDetails.ReasoningTokens))
		}
		span.AddEvent("tokens.usage", otel_trace.WithAttributes(usageAttrs...))
	}

	return nil
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

// injectTracerMiddleware copies the echo-opentelemetry tracer into request.Context
// so handlers and downstream code can use otelctx.Tracer(ctx).
func injectTracerMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if t, ok := c.Get(echo_otel.TracerKey).(otel_trace.Tracer); ok {
				ctx := otel_ctx.WithTracer(c.Request().Context(), t)
				c.SetRequest(c.Request().WithContext(ctx))
			}
			return next(c)
		}
	}
}

// concurrencyLimiter returns a middleware that limits the number of concurrent
// in-flight requests. When the limit is reached, new requests receive 429.
func concurrencyLimiter(limit int) echo.MiddlewareFunc {
	sem := make(chan struct{}, limit)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
				return next(c)
			default:
				log.Printf("rejected request path=%s status=429 reason=at_capacity", c.Path())
				return c.JSON(http.StatusTooManyRequests, models.ErrorResponse{
					Error: models.ErrorDetail{
						Message: "Too many concurrent requests. Try again later.",
					},
				})
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Request pipeline steps
// ---------------------------------------------------------------------------

func (s *ProxyServer) checkAuthorization(
	header http.Header,
) (string, error) {

	token := extractBearerToken(header.Get("Authorization"))
	if token == "" {
		return "", &httpError{
			Code:    http.StatusUnauthorized,
			Message: "Missing Authorization bearer token",
		}
	}
	return token, nil
}

// readAndParseBody reads and JSON-decodes the request body in one pass
// with a size limit enforced via io.LimitReader.
func (s *ProxyServer) readAndParseBody(
	ctx context.Context,
	r *http.Request,
) (map[string]any, error) {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "readAndParseBody")
	defer span.End()

	limited := io.LimitReader(r.Body, s.cfg.MaxRequestBodyBytes+1)
	var payload map[string]any
	decoder := json.NewDecoder(limited)
	if err := decoder.Decode(&payload); err != nil {
		if decoder.InputOffset() > s.cfg.MaxRequestBodyBytes {
			span.SetStatus(codes.Error, "request too large")
			return nil, &httpError{
				Code:    http.StatusRequestEntityTooLarge,
				Message: fmt.Sprintf("Request body too large; limit is %d bytes", s.cfg.MaxRequestBodyBytes),
			}
		}
		span.SetStatus(codes.Error, fmt.Sprintf("invalid JSON: %v", err))
		return nil, &httpError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("Invalid JSON: %v", err),
		}
	}

	span.AddEvent("body.decoded", otel_trace.WithAttributes(
		attribute.Int64("bytes_read", decoder.InputOffset()),
	))

	return payload, nil
}

// prepareUpstream transforms the payload for the upstream and checks
// the missing-reasoning strategy. On strict rejection, returns a 409 error.
func (s *ProxyServer) prepareUpstream(
	ctx context.Context,
	payload map[string]any,
	token string,
) (*models.PreparedRequest, error) {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "prepareUpstream")
	defer span.End()

	prepared := transform.PrepareUpstreamRequest(ctx, payload, s.cfg, s.reasoningStore, token)

	rawMessages, _ := payload["messages"].([]any)
	upstreamMessages, _ := prepared.Payload["messages"].([]any)
	span.AddEvent("prepare.result", otel_trace.WithAttributes(
		attribute.Int("messages.count", len(rawMessages)),
		attribute.Int("messages.upstream_count", len(upstreamMessages)),
		attribute.Int("patched_count", prepared.PatchedReasoningMessages),
		attribute.Int("missing_count", prepared.MissingReasoningMessages),
		attribute.Int("recovered_count", prepared.RecoveredReasoningMessages),
		attribute.Int("recovery_iterations", len(prepared.RecoverySteps)),
		attribute.Int("truncated_count", prepared.TruncatedMessages),
		attribute.Int("truncated_estimated_tokens", prepared.TruncatedEstimatedTokens),
		attribute.Bool("truncation_skipped", prepared.TruncationSkipped),
		attribute.Int("store.lookups", prepared.StoreLookups),
		attribute.Int("tools.dropped", prepared.DroppedTools),
		attribute.String("tool_choice.note", prepared.ToolChoiceNote),
	))

	if prepared.MissingReasoningMessages > 0 && s.cfg.MissingReasoningStrategy == "reject" {
		span.SetStatus(codes.Error, fmt.Sprintf("missing reasoning rejected for %d messages", prepared.MissingReasoningMessages))
		return nil, &httpError{
			Code: http.StatusConflict,
			Message: fmt.Sprintf(
				"deepseek-cursor-proxy is running in strict missing-reasoning mode and cannot automatically "+
					"recover this thinking-mode tool-call history because cached DeepSeek reasoning_content is "+
					"missing for %d assistant message(s). Restart without --missing-reasoning-strategy reject, "+
					"or pass --missing-reasoning-strategy recover, so the proxy can recover from partial chat "+
					"history automatically.", prepared.MissingReasoningMessages),
		}
	}

	return prepared, nil
}

// buildUpstreamRequest creates and configures the HTTP request for the upstream.
// Returns the request, the marshalled body bytes, and the stream flag.
func (s *ProxyServer) buildUpstreamRequest(
	ctx context.Context,
	r *http.Request,
	prepared *models.PreparedRequest,
	token string,
) (
	upReq *http.Request,
	upstreamBody []byte,
	isStream bool,
	err error,
) {
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "buildUpstreamRequest")
	defer span.End()

	buf := new(bytes.Buffer)
	if err := json.NewEncoder(buf).Encode(prepared.Payload); err != nil {
		span.SetStatus(codes.Error, "payload marshal failed")
		return nil, nil, false, &httpError{
			Code:    http.StatusInternalServerError,
			Message: "Internal error preparing request",
		}
	}
	upstreamBody = buf.Bytes()

	upstreamURL := fmt.Sprintf("%s/chat/completions", s.cfg.UpstreamBaseURL)
	isStream, _ = prepared.Payload["stream"].(bool)

	upReq, err = http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		upstreamURL,
		buf,
	)
	if err != nil {
		span.SetStatus(codes.Error, "failed to create upstream request")
		return nil, nil, false, &httpError{
			Code:    http.StatusInternalServerError,
			Message: "Internal error creating upstream request",
		}
	}

	upReq.Header.Set("Authorization", token)
	upReq.Header.Set("Content-Type", "application/json")
	if isStream {
		upReq.Header.Set("Accept", "text/event-stream")
	} else {
		upReq.Header.Set("Accept", "application/json")
	}
	upReq.Header.Set("Accept-Encoding", "identity")
	upReq.Header.Set("User-Agent", serverVersion)
	if al := r.Header.Get("Accept-Language"); al != "" {
		upReq.Header.Set("Accept-Language", al)
	}

	return upReq, upstreamBody, isStream, nil
}

// doUpstream sends the request to the upstream API.
func (s *ProxyServer) doUpstream(
	ctx context.Context,
	upReq *http.Request,
	body []byte,
	upstreamModel string,
	upstreamEffort string,
) (*http.Response, error) {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "doUpstream")
	defer span.End()

	span.SetAttributes(
		attribute.String("upstream.model", upstreamModel),
		attribute.String("upstream.reasoning_effort", upstreamEffort),
	)

	upResp, err := s.upstreamRoundTrip(ctx, upReq, body)
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, &httpError{
			Code:    http.StatusBadGateway,
			Message: fmt.Sprintf("Upstream request failed: %v", err),
		}
	}

	return upResp, nil
}

// upstreamRoundTrip sends the request upstream, retrying transient failures
// (429, 5xx, connection errors) with backoff. Retries happen before anything
// is written to the client, so Cursor only sees the final outcome. After the
// last attempt the upstream response (or error) is returned as is.
//
// The body is replayed from memory on every attempt: an *http.Request body
// is consumed by the first Do, so reusing the request sent an empty body.
func (s *ProxyServer) upstreamRoundTrip(
	ctx context.Context,
	upReq *http.Request,
	body []byte,
) (*http.Response, error) {
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "upstreamRoundTrip")
	defer span.End()

	if s.httpClient == nil {
		return nil, fmt.Errorf("http client is nil")
	}

	// Circuit breaker: fast-fail while the upstream is known to be down.
	if err := s.circuitBreaker.allow(); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	maxRetries := s.cfg.UpstreamMaxRetries
	for attempt := 0; ; attempt++ {
		req := upReq.Clone(upReq.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}

		resp, err := s.httpClient.Do(req)
		reason, retryAfter := retryReason(upReq.Context(), resp, err)
		if reason == "" || attempt >= maxRetries {
			span.SetAttributes(attribute.Int("upstream.attempts", attempt+1))
			switch {
			case reason != "":
				// Retries exhausted on a transient failure.
				s.circuitBreaker.failure()
			case err == nil:
				s.circuitBreaker.success()
			}
			return resp, err
		}
		if resp != nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}

		delay := retryDelay(s.retryBaseDelay, attempt, retryAfter)
		log.Printf("upstream %s; retry %d/%d in %s", reason, attempt+1, maxRetries, delay.Round(time.Millisecond))
		span.AddEvent("upstream.retry", otel_trace.WithAttributes(
			attribute.Int("attempt", attempt+1),
			attribute.String("reason", reason),
			attribute.Int64("delay_ms", delay.Milliseconds()),
		))

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-upReq.Context().Done():
			timer.Stop()
			return nil, upReq.Context().Err()
		}
	}
}

// retryReason reports why an upstream attempt should be retried, or "" when
// it should not. retryAfter is the server-requested delay, if any.
func retryReason(ctx context.Context, resp *http.Response, err error) (string, time.Duration) {
	if err != nil {
		if ctx.Err() != nil {
			return "", 0 // client went away; nothing to retry for
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "", 0 // already waited request_timeout; retrying doubles it
		}
		return fmt.Sprintf("connection error (%v)", err), 0
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return fmt.Sprintf("status %d", resp.StatusCode), parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return "", 0
}

const maxRetryDelay = 20 * time.Second

// retryDelay is exponential backoff with jitter (base, 2*base, 4*base, ...),
// overridden by Retry-After; both capped at maxRetryDelay.
func retryDelay(base time.Duration, attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, maxRetryDelay)
	}
	d := base << attempt
	d += time.Duration(rand.Int64N(int64(d)/4 + 1)) // up to +25% jitter
	return min(d, maxRetryDelay)
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// handleUpstreamError reads and forwards an error response from the upstream.
func (s *ProxyServer) handleUpstreamError(
	ctx context.Context,
	w http.ResponseWriter,
	upResp *http.Response,
) {
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "handleUpstreamError")
	defer span.End()

	if upResp == nil {
		log.Printf("handleUpstreamError: nil response")
		w.WriteHeader(http.StatusBadGateway)
		return
	}

	bodyBytes, _ := io.ReadAll(upResp.Body)
	log.Printf("upstream error status=%d", upResp.StatusCode)
	span.SetStatus(codes.Error, fmt.Sprintf("upstream returned %d", upResp.StatusCode))
	w.Header().Set(echo.HeaderContentType, "application/json")
	w.WriteHeader(upResp.StatusCode)
	w.Write(bodyBytes)
}

// proxyResponse dispatches to streaming or regular response proxying.
func (s *ProxyServer) proxyResponse(
	ctx context.Context,
	w http.ResponseWriter,
	upResp *http.Response,
	prepared *models.PreparedRequest,
	stream bool,
) *proxyResponseResult {
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "proxyResponse")
	defer span.End()

	if stream {
		return s.proxyStreamingResponse(ctx, w, upResp, prepared)
	}
	return s.proxyRegularResponse(ctx, w, upResp, prepared)
}

// ---------------------------------------------------------------------------
// Response proxying
// ---------------------------------------------------------------------------

type proxyResponseResult struct {
	sent  bool
	usage *models.Usage
}

// sseLineResult holds the outcome of processing one SSE line.
type sseLineResult struct {
	processTime  time.Duration
	writeTime    time.Duration
	bytesWritten int64
	notice       string
	chunkUsage   *models.Usage
	writeErr     error
	fin          bool
}

// processSSELine rewrites one SSE line and writes it to the client.
func (s *ProxyServer) processSSELine(
	ctx context.Context,
	line string,
	w http.ResponseWriter,
	flusher http.Flusher,
	prepared *models.PreparedRequest,
	accumulator *streaming.StreamAccumulator,
	displayAdapter *streaming.CursorReasoningDisplayAdapter,
	contexts []models.ResponseContext,
	pendingNotice string,
) sseLineResult {
	beforeProcess := time.Now()
	rewritten, fin, notice, chunkUsage := s.rewriteSSELine(
		ctx,
		line,
		prepared.OriginalModel,
		accumulator,
		prepared.CacheNamespace,
		contexts,
		displayAdapter,
		pendingNotice,
	)
	processTime := time.Since(beforeProcess)

	beforeWrite := time.Now()
	n, writeErr := w.Write([]byte(rewritten))
	writeTime := time.Since(beforeWrite)
	if writeErr == nil {
		flusher.Flush()
	}

	return sseLineResult{
		processTime:  processTime,
		writeTime:    writeTime,
		bytesWritten: int64(n),
		notice:       notice,
		chunkUsage:   chunkUsage,
		writeErr:     writeErr,
		fin:          fin,
	}
}

func (s *ProxyServer) proxyRegularResponse(
	ctx context.Context,
	w http.ResponseWriter,
	upResp *http.Response,
	prepared *models.PreparedRequest,
) *proxyResponseResult {
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "proxyRegularResponse")
	defer span.End()

	if upResp == nil || upResp.Body == nil {
		log.Printf("upstream response or body is nil")
		return &proxyResponseResult{sent: false}
	}

	bodyBytes, err := io.ReadAll(upResp.Body)
	if err != nil {
		log.Printf("failed to read upstream response: %v", err)
		return &proxyResponseResult{sent: false}
	}

	usage := usageFromBody(bodyBytes)

	rewritten, err := transform.RewriteResponseBody(
		ctx,
		bodyBytes,
		prepared.OriginalModel,
		s.reasoningStore,
		prepared.RecordResponseMessages,
		prepared.CacheNamespace,
		prepared.RecoveryNotice,
		prepared.RecordResponseScope,
		prepared.RecordResponseMessages,
		prepared.RecordResponseContexts,
		s.cfg.DisplayReasoning,
		s.cfg.CollapsibleReasoning,
	)
	if err != nil {
		log.Printf("failed to rewrite response: %v", err)
		rewritten = bodyBytes
	}

	w.Header().Set(echo.HeaderContentType, upResp.Header.Get("Content-Type"))
	w.WriteHeader(upResp.StatusCode)

	_, writeErr := w.Write(rewritten)
	return &proxyResponseResult{
		sent:  writeErr == nil,
		usage: usage,
	}
}

func (s *ProxyServer) proxyStreamingResponse(
	ctx context.Context,
	w http.ResponseWriter,
	upResp *http.Response,
	prepared *models.PreparedRequest,
) *proxyResponseResult {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "proxyStreamingResponse")
	defer span.End()

	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "close")
	w.WriteHeader(upResp.StatusCode)

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Printf("streaming not supported by ResponseWriter")
		return &proxyResponseResult{sent: false}
	}

	accumulator := streaming.NewStreamAccumulator()
	var displayAdapter *streaming.CursorReasoningDisplayAdapter
	if s.cfg.DisplayReasoning {
		displayAdapter = streaming.NewCursorReasoningDisplayAdapter(s.cfg.CollapsibleReasoning)
	}

	contexts := prepared.RecordResponseContexts
	pendingNotice := prepared.RecoveryNotice
	finalized := false

	if s.reasoningStore != nil {
		defer s.storeUnfinishedStreamReasoning(ctx, accumulator, contexts, prepared.CacheNamespace, &finalized)
	}

	if upResp.Body == nil {
		log.Printf("upstream response body is nil")
		return &proxyResponseResult{sent: false}
	}

	reader := bufio.NewReader(upResp.Body)
	return s.readUpstreamStream(ctx, w, reader, flusher, prepared, accumulator, displayAdapter, contexts, pendingNotice, &finalized)
}

// readUpstreamStream reads SSE lines from the upstream response body and streams
// rewritten chunks to the client. This is the long-running part of streaming.
func (s *ProxyServer) readUpstreamStream(
	ctx context.Context,
	w http.ResponseWriter,
	reader *bufio.Reader,
	flusher http.Flusher,
	prepared *models.PreparedRequest,
	accumulator *streaming.StreamAccumulator,
	displayAdapter *streaming.CursorReasoningDisplayAdapter,
	contexts []models.ResponseContext,
	pendingNotice string,
	finalized *bool,
) *proxyResponseResult {

	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "readUpstreamStream")
	defer span.End()

	var (
		usage        *models.Usage
		chunks       int
		bytesWritten int64
		tRead        time.Duration
		tProcess     time.Duration
		tWrite       time.Duration
	)

	for {
		beforeRead := time.Now()
		line, err := reader.ReadString('\n')
		tRead += time.Since(beforeRead)
		if err != nil {
			if err == io.EOF {
				break
			}
			log.Printf("upstream streaming read failed: %v", err)
			return &proxyResponseResult{sent: false, usage: usage}
		}

		result := s.processSSELine(ctx, line, w, flusher, prepared, accumulator, displayAdapter, contexts, pendingNotice)
		tProcess += result.processTime
		tWrite += result.writeTime
		if result.chunkUsage != nil {
			usage = result.chunkUsage
		}
		pendingNotice = result.notice
		chunks++
		bytesWritten += result.bytesWritten
		if result.writeErr != nil {
			return &proxyResponseResult{sent: false, usage: usage}
		}
		if result.fin {
			*finalized = true
			break
		}
	}

	span.AddEvent("stream.stats", otel_trace.WithAttributes(
		attribute.Int("chunks", chunks),
		attribute.Int64("bytes_written", bytesWritten),
		attribute.Int64("read_wait_ms", tRead.Milliseconds()),
		attribute.Int64("process_ms", tProcess.Milliseconds()),
		attribute.Int64("write_ms", tWrite.Milliseconds()),
	))

	return &proxyResponseResult{sent: true, usage: usage}
}

// storeUnfinishedStreamReasoning stores whatever reasoning was received when
// the stream ended without [DONE] (user pressed Stop, upstream read failure).
// It runs with a non-cancellable context: on Stop the request context is
// already cancelled, and writing with it would silently drop the reasoning.
func (s *ProxyServer) storeUnfinishedStreamReasoning(
	ctx context.Context,
	accumulator *streaming.StreamAccumulator,
	contexts []models.ResponseContext,
	cacheNamespace string,
	finalized *bool,
) {
	if *finalized || s.reasoningStore == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	ctx, span := otel_ctx.Tracer(ctx).Start(ctx, "storeUnfinishedStreamReasoning")
	defer span.End()

	stored := 0
	for _, rc := range contexts {
		stored += accumulator.StoreReasoning(ctx, s.reasoningStore, rc.Scope, cacheNamespace, rc.Messages...)
	}
	span.SetAttributes(attribute.Int("stored_keys", stored))
}

func (s *ProxyServer) rewriteSSELine(
	ctx context.Context,
	line string,
	originalModel string,
	accumulator *streaming.StreamAccumulator,
	cacheNamespace string,
	contexts []models.ResponseContext,
	displayAdapter *streaming.CursorReasoningDisplayAdapter,
	recoveryNotice string,
) (string, bool, string, *models.Usage) {
	stripped := strings.TrimSpace(line)
	if !strings.HasPrefix(stripped, "data:") {
		return line, false, recoveryNotice, nil
	}

	data := strings.TrimSpace(stripped[5:])
	if data == "[DONE]" {
		var prefix string
		if displayAdapter == nil {
			if recoveryNotice != "" {
				chunk := transform.RecoveryNoticeChunk(originalModel)
				encoded, _ := transform.SSEEncode(chunk)
				prefix = string(encoded)
			}
			return prefix + "data: [DONE]\n\n", true, "", nil
		}

		closingChunk := displayAdapter.FlushChunk(originalModel)
		if closingChunk != nil {
			encoded, _ := transform.SSEEncode(closingChunk)
			prefix += string(encoded)
		}
		if recoveryNotice != "" {
			chunk := transform.RecoveryNoticeChunk(originalModel)
			encoded, _ := transform.SSEEncode(chunk)
			prefix += string(encoded)
		}
		return prefix + "data: [DONE]\n\n", true, "", nil
	}

	var chunk map[string]any
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return line, false, recoveryNotice, nil
	}

	if recoveryNotice != "" && transform.InjectRecoveryNotice(chunk, recoveryNotice) {
		recoveryNotice = ""
	}

	accumulator.IngestChunk(chunk)

	if s.reasoningStore != nil {
		for _, rc := range contexts {
			accumulator.StoreReadyReasoning(ctx, s.reasoningStore, rc.Scope, cacheNamespace, rc.Messages)
		}
	}

	var chunkUsage *models.Usage
	if usageRaw, ok := chunk["usage"].(map[string]any); ok {
		chunkUsage = usageFromMap(usageRaw)
	}

	if displayAdapter != nil {
		displayAdapter.RewriteChunk(chunk)
	}

	if model, ok := chunk["model"].(string); ok && model != "" {
		chunk["model"] = originalModel
	}

	encoded, err := json.Marshal(chunk)
	if err != nil {
		return line, false, recoveryNotice, chunkUsage
	}

	ending := "\n"
	if strings.HasSuffix(line, "\r\n") {
		ending = "\r\n"
	}
	return fmt.Sprintf("data: %s%s", string(encoded), ending), false, recoveryNotice, chunkUsage
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func extractBearerToken(authHeader string) string {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" || strings.TrimSpace(parts[1]) == "" {
		return ""
	}
	return "Bearer " + strings.TrimSpace(parts[1])
}

func usageFromBody(body []byte) *models.Usage {
	var resp models.ChatCompletionResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil
	}
	return resp.Usage
}

func usageFromMap(m map[string]any) *models.Usage {
	usage := &models.Usage{}
	if v, ok := m["prompt_tokens"].(float64); ok {
		usage.PromptTokens = int(v)
	}
	if v, ok := m["completion_tokens"].(float64); ok {
		usage.CompletionTokens = int(v)
	}
	if v, ok := m["total_tokens"].(float64); ok {
		usage.TotalTokens = int(v)
	}
	if details, ok := m["completion_tokens_details"].(map[string]any); ok {
		cd := &models.CompletionTokensDetails{}
		if v, ok := details["reasoning_tokens"].(float64); ok {
			cd.ReasoningTokens = int(v)
		}
		usage.CompletionTokensDetails = cd
	}
	if v, ok := m["prompt_cache_hit_tokens"].(float64); ok {
		usage.PromptCacheHitTokens = int(v)
	}
	if v, ok := m["prompt_cache_miss_tokens"].(float64); ok {
		usage.PromptCacheMissTokens = int(v)
	}
	return usage
}

func headerMap(h http.Header) map[string]string {
	result := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			result[k] = v[0]
		}
	}
	return result
}

func responseHeaders(resp *http.Response) map[string]string {
	if resp == nil {
		return nil
	}
	result := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		if len(v) > 0 {
			result[k] = v[0]
		}
	}
	return result

}

// requestTimeout returns the configured upstream timeout. It bounds the wait
// for response headers and the maximum silence between body reads, never the
// total duration: long reasoning streams must not be cut off midway.
func requestTimeout(cfg *config.Config) time.Duration {
	return time.Duration(cfg.RequestTimeout * float64(time.Second))
}

func newUpstreamClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = timeout
	return &http.Client{Transport: transport}
}

// idleTimeoutBody cancels the upstream request when no bytes arrive for the
// given duration.
type idleTimeoutBody struct {
	io.ReadCloser
	timeout  time.Duration
	timer    *time.Timer
	timedOut atomic.Bool
}

func newIdleTimeoutBody(body io.ReadCloser, timeout time.Duration, cancel context.CancelFunc) io.ReadCloser {
	if body == nil || timeout <= 0 {
		return body
	}
	b := &idleTimeoutBody{ReadCloser: body, timeout: timeout}
	b.timer = time.AfterFunc(timeout, func() {
		b.timedOut.Store(true)
		cancel()
	})
	return b
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.timeout)
	}
	if err != nil && err != io.EOF && b.timedOut.Load() {
		err = fmt.Errorf("upstream sent no data for %s: %w", b.timeout, err)
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	b.timer.Stop()
	return b.ReadCloser.Close()
}
